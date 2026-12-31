package twin

import (
	"archive/tar"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/meirka8/twin/internal/cellgrid"
)

func TestSafeText(t *testing.T) {
	for _, c := range []struct{ s, want string }{
		{"plain name.txt", "plain name.txt"},
		{"שלום 日本語 🎉", "שלום 日本語 🎉"},
		{"osc\x1b]52;c;aGk=\x07", "osc?]52;c;aGk=?"},
		{"clear\x1b[2J", "clear?[2J"},
		{"a\rb\nc\bd", "a?b?c?d"},
		{"tab\tname", "tab→name"},
		{"del\x7f", "del?"},
		{"c1\u009b31m", "c1?31m"},
		{"bad\xff\xfe.txt", "bad??.txt"},
		{"rlo\u202etxt.exe", "rlo?txt.exe"},
		{"iso\u2066x\u2069", "iso?x?"},
		{"lrm\u200erlm\u200falm\u061c", "lrm?rlm?alm?"},
		{"ls\u2028ps\u2029", "ls?ps?"},
		{"\u200d", "\u200d"}, // A joiner holds emoji together: it stays
	} {
		if got := safeText(c.s); got != c.want {
			t.Errorf("safeText(%q) = %q, want %q", c.s, got, c.want)
		}
	}
	if got, want := safePreview("a\tb\r\nc\x1b[2J\rd\n"), "a    b\nc?[2J?d\n"; got != want {
		t.Errorf("safePreview = %q, want %q", got, want)
	}
}

// hostileNames are file names that would drive the terminal if drawn as they are.
var hostileNames = []string{
	"osc52\x1b]52;c;cHduZWQ=\x07.txt", // Writes the clipboard
	"title\x1b]0;pwned\x07.txt",       // Sets the window title
	"clear\x1b[2J\x1b[H.txt",          // Clears the screen, moves the cursor home
	"cr\rover.txt",
	"bs\b\b\bx.txt",
	"bell\x07.txt",
	"c1\u009b2J.txt", // CSI as one C1 character
	"bad\xff\xfe.txt",
	"rlo\u202etxt.exe",
	"rlm\u200fls\u2028.txt",
	"tab\tand\nnewline.txt",
}

// sgr matches the escape sequences Twin's styles emit, the only ones a frame may hold.
var sgr = regexp.MustCompile("\x1b\\[[0-9;:]*m")

// assertInert fails if screen holds anything that drives the terminal besides the styles'
// own colour sequences: no other escape, no control character but the line breaks, no C1
// control, bidi override or invalid UTF-8.
func assertInert(t *testing.T, where, screen string) {
	t.Helper()
	for _, line := range strings.Split(sgr.ReplaceAllString(screen, ""), "\n") {
		for i := 0; i < len(line); {
			r, size := utf8.DecodeRuneInString(line[i:])
			if unsafeRune(r, size) {
				t.Errorf("%s: %q reaches the screen, in line %q", where, line[i:i+size], line)
				break
			}
			i += size
		}
	}
}

// assertInertInWindow is assertInert for the frame of a window (a Session's) of m, which
// also holds the marks of right-to-left text (bidi.go). They are Twin's own: a start and
// its end on one line, around text that has a right-to-left character (but in the key
// bar, whose every title is a text, and for a line of a paragraph read from the right,
// which is a field read from the right whatever that line holds), and without them the
// frame is twin-fm's of the same model, byte for byte, which is inert. So no name, path or text of a file makes a mark,
// in any place that draws one. It returns the fields of the frame, row by row.
func assertInertInWindow(t *testing.T, where string, m model) [][]cellgrid.Field {
	t.Helper()
	w := inWindow(m)
	screen := w.render()
	for _, line := range strings.Split(screen, "\n") {
		open := false
		for _, mark := range sdsMark.FindAllString(line, -1) {
			if start := mark != sdsEnd; start == open {
				t.Errorf("%s: the marks of %q are not a start and its end, one after the other", where, line)
				break
			} else {
				open = start
			}
		}
		if open {
			t.Errorf("%s: a mark is left open in %q", where, line)
		}
	}
	assertInert(t, where, unmarked(screen))
	if unmarked(screen) != m.render() {
		t.Errorf("%s: the frame without its marks is not twin-fm's", where)
	}
	g := cellgrid.Parse(screen, w.width, w.height)
	if g.Skipped != 0 {
		t.Errorf("%s: the grid leaves %d things of the frame out", where, g.Skipped)
	}
	keys := -1 // The key bar's row, when it is shown
	if w.bars().keys > 0 {
		keys = w.height - 1
	}
	fields := make([][]cellgrid.Field, g.Height())
	for y := range g.Height() {
		fields[y] = slices.Clone(g.Fields(y))
		for _, f := range fields[y] {
			text := cellsText(g.Row(y)[f.X0:f.X1])
			if rtl, _ := direction(text); !rtl && y != keys && !f.RTL {
				t.Errorf("%s: row %d has the field %v around %q, which has no right-to-left character", where, y, f, text)
			}
		}
	}
	if n := len(sdsMark.FindAllString(screen, -1)); keys < 0 && n%2 != 0 {
		t.Errorf("%s: %d marks", where, n)
	}
	return fields
}

// Every place that draws a name, a path, an error or a file's text draws it inert, in
// twin-fm and in a window.
func TestHostileNamesRenderInert(t *testing.T) {
	screen := func(where string, m model) {
		t.Helper()
		assertInert(t, where, m.render())
		assertInertInWindow(t, where+", in a window", m)
	}
	base := filepath.Join(t.TempDir(), "dir\x1b[2J\u202e")
	src, dst := filepath.Join(base, "src"), filepath.Join(base, "dst")
	mkdirs(t, base, "src", "dst")
	for _, name := range hostileNames {
		for _, dir := range []string{src, dst} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("text\x1b]52;c;aGk=\x07 \x1b[2J\u009b\tend\r\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The base is a repository on a branch with a hostile name, where git reports every
	// hostile file as untracked: the header shows the branch, the rows their marks.
	mkdirs(t, base, ".git")
	if err := os.WriteFile(filepath.Join(base, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	status := "# branch.oid (initial)\x00# branch.head evil\x1b]0;pwned\x07\u202e\x1b[2J\x00# branch.ab +1 -2\x00"
	for _, name := range hostileNames {
		status += "? src/" + name + "\x00"
	}
	stubStatus(t, func(context.Context, string, []string) ([]byte, error) { return []byte(status), nil })
	// A link whose target is hostile, shown in the status bar.
	const link = "link"
	if err := os.Symlink("target\x1b]52;c;cHduZWQ=\x07\u202e\r", filepath.Join(src, link)); err != nil {
		t.Fatal(err)
	}

	m := newTestModel(t, src, dst)
	if len(m.leftPane.files) != len(hostileNames)+2 {
		t.Fatalf("listed %d entries, want %d", len(m.leftPane.files), len(hostileNames)+2)
	}
	if m.leftPane.git == nil || len(m.leftPane.gitMarks) != len(hostileNames) {
		t.Fatalf("git status %+v, marks %v", m.leftPane.git, m.leftPane.gitMarks)
	}
	wide := send(t, m, tea.WindowSizeMsg{Width: 240, Height: 30}) // Room for the whole header
	if h := ansi.Strip(wide.leftPane.view(&wide.styles, wide.listing())); !strings.Contains(h, "dir?[2J?/src  evil?]0;pwned???[2J ↑1 ↓2 ●11 ") {
		t.Errorf("header without the path or the branch:\n%s", h)
	}
	screen("wide panes", wide)
	screen("status bar on a hostile link target", cursorTo(t, m, link))
	screen("info of a hostile link target", send(t, cursorTo(t, m, link), ctrlL))
	// An owner and a group: here the names a uid and a gid have, on an SFTP pane whatever
	// the server says. In the status line, and in info with the details read and without.
	const evilOwner, shownOwner = "ro\x1b[2]ot\u202e\x1b[2J", "ro?[2]ot??[2J"
	owned := cursorTo(t, wide, hostileNames[0])
	owned.leftPane.files, owned.leftPane.all = slices.Clone(owned.leftPane.files), slices.Clone(owned.leftPane.all)
	for _, files := range [][]file{owned.leftPane.files, owned.leftPane.all} {
		for i := range files {
			files[i].Owner = evilOwner
		}
	}
	owns := func(where string, m model, texts ...string) {
		t.Helper()
		screen(where, m)
		for _, text := range texts {
			if frame := ansi.Strip(m.render()); !strings.Contains(frame, text) {
				t.Errorf("%s: no %q in the frame:\n%s", where, text, frame)
			}
		}
	}
	owns("status bar with a hostile owner", owned, "| "+shownOwner+" |")
	ownedInfo := send(t, owned, ctrlL)
	if !ownedInfo.panel.info.local || ownedInfo.panel.file.Owner != evilOwner {
		t.Fatalf("info read %+v of %+v", ownedInfo.panel.info, ownedInfo.panel.file)
	}
	ownedInfo.panel.info.owner, ownedInfo.panel.info.group = evilOwner, "g"+evilOwner
	owns("info with a hostile owner and group", ownedInfo, "Owner", shownOwner+" (", "g"+shownOwner+" (")
	ownedInfo.panel.info.local = false // As a source that is not local has it: the listing's owner
	owns("info with a listing's hostile owner", ownedInfo, "Owner", shownOwner)
	// Quick view lists a folder's hostile names; the panel's footer names the hostile path.
	up := newTestModel(t, base, dst)
	screen("quick view of a folder of hostile names", send(t, cursorTo(t, up, "src"), ctrlQ))
	screen("info of a folder with a hostile path", send(t, cursorTo(t, up, "src"), ctrlL))
	// The folder preview: the tree two levels deep and the sizes, in quick view and F3.
	tree := newTestModel(t, filepath.Dir(base), dst)
	screen("quick view of a tree of hostile names", send(t, cursorTo(t, tree, filepath.Base(base)), ctrlQ))
	screen("viewer on a tree of hostile names", send(t, cursorTo(t, tree, filepath.Base(base)), press(tea.KeyF3)))
	screen("viewer on a folder of hostile names", send(t, cursorTo(t, up, "src"), press(tea.KeyF3)))
	screen("viewer on a hostile file", send(t, cursorTo(t, m, hostileNames[0]), press(tea.KeyF3)))
	selected := m
	for range hostileNames {
		selected = send(t, selected, press(tea.KeyInsert))
	}
	screen("footer with a selection", selected)
	// The command line's list of completions (cmdline_complete.go) names every hostile file.
	t.Setenv("SHELL", "/bin/bash")
	listed := send(t, send(t, wide, key(':')), tea.PasteMsg{Content: "ls ''"})
	for range 2 { // Nothing in common to add, then the list
		listed = send(t, listed, press(tea.KeyTab))
	}
	if list, _ := cmdline(t, listed).shownNote(&listed); !strings.Contains(list, "osc52?]52;c;cHduZWQ=?.txt") {
		t.Errorf("no list of the hostile names: %q", list)
	}
	screen("command line listing hostile names", listed)
	// Multi-rename: the table of old and new names, and errors about a mask and a pattern.
	mr := send(t, selected, ctrl('m'))
	if _, ok := top(mr).(multiRenameModal); !ok {
		t.Fatalf("no multi-rename dialog: %T", top(mr))
	}
	screen("multi-rename", mr)
	screen("multi-rename, new names", setField(t, mr, mrName, "[N]\u202e\x1b[2J"))
	screen("multi-rename, bad mask", setField(t, mr, mrName, "[\x1b]0;x\a]"))
	bad := setField(t, mr, mrFind, "(\x1b]52;c;x\a\u202e")
	bad.modals[len(bad.modals)-1] = func() modal { d := top(bad).(multiRenameModal); d.regex = true; return d.refresh() }()
	screen("multi-rename, bad pattern", bad)
	screen("multi-rename, Enter refused", send(t, bad, press(tea.KeyEnter)))

	// A prompt draws what is typed or pasted into it through safeText, and keeps the value.
	// Each name alone, so that the field never scrolls the hostile part out of view.
	for _, name := range hostileNames {
		prompt := send(t, runAction(t, m, "mkdir"), tea.PasteMsg{Content: name})
		screen("mkdir prompt with "+name+" pasted", prompt)
	}
	prompt := send(t, runAction(t, m, "mkdir"), tea.PasteMsg{Content: "rlo\u202etxt.exe"})
	if in, ok := top(prompt).(inputModal); !ok || in.input.Value() != "rlo\u202etxt.exe" {
		t.Errorf("the prompt does not keep the pasted value as it is")
	}

	// The command line: its prompt is the hostile folder, its text what is pasted, and the
	// history list draws hostile lines.
	for _, name := range hostileNames {
		screen("command line with "+name+" pasted", send(t, runAction(t, m, "command_line"), tea.PasteMsg{Content: name}))
	}
	if cl := runAction(t, m, "command_line"); !strings.Contains(ansi.Strip(cl.render()), "/src ❯") {
		t.Errorf("command line without its prompt:\n%s", ansi.Strip(cl.render()))
	}
	hist := m
	hist.cmdHistory = newCmdHistory("", 0)
	for _, name := range hostileNames {
		if _, err := hist.cmdHistory.record("echo " + name); err != nil && !strings.Contains(name, "\n") && !strings.Contains(name, "\r") {
			t.Fatal(err)
		}
	}
	screen("command history", runAction(t, hist, "command_history"))
	screen("command line from the history", send(t, runAction(t, hist, "command_history"), press(tea.KeyEnter)))

	screen("panes", m)
	for _, name := range hostileNames {
		m := cursorTo(t, m, name)
		screen("status bar on "+name, m)
		screen("brief, on "+name, send(t, m, alt('t')))
		screen("preview of "+name, send(t, m, alt('v')))
		screen("quick view of "+name, send(t, m, ctrlQ))
		screen("info of "+name, send(t, m, ctrlL))
		screen("delete prompt for "+name, send(t, m, delKey))
		screen("conflict prompt for "+name, send(t, m, alt('c')))
		one := m
		one.leftPane.selected = map[string]fileID{} // The cursor's file alone: a selection could hold the link
		two := one                                  // The cursor's file and another one, selected
		two.leftPane.selected = map[string]fileID{}
		other := false
		for _, f := range two.leftPane.files {
			if !f.IsParent && !f.IsSymlink && (f.Name == name || !other) {
				two.leftPane.selected[f.Path] = f.ID
				other = other || f.Name != name
			}
		}
		for _, d := range []struct {
			what   string
			m      model
			opened func(modal) bool
		}{
			{"permissions dialog", runAction(t, one, "chmod"), func(md modal) bool { _, ok := md.(chmodModal); return ok }},
			{"owner dialog", runAction(t, one, "chown"), func(md modal) bool { _, ok := md.(chownModal); return ok }},
			{"symlink prompt", runAction(t, one, "symlink"), func(md modal) bool { _, ok := md.(inputModal); return ok }},
			{"hard link question", runAction(t, two, "hardlink"),
				func(md modal) bool { _, ok := md.(confirmModal); return ok }},
			{"pack dialog", runAction(t, one, "pack"), func(md modal) bool { _, ok := md.(packModal); return ok }},
			{"pack dialog of two", runAction(t, two, "pack"), func(md modal) bool { _, ok := md.(packModal); return ok }},
			{"pack dialog, name refused", send(t, send(t, runAction(t, one, "pack"), tea.PasteMsg{Content: "/\x1b[2J\u202e"}), press(tea.KeyEnter)),
				func(md modal) bool { _, ok := md.(packModal); return ok }},
		} {
			if !d.opened(top(d.m)) {
				t.Fatalf("%s for %q: %T opened, log %q", d.what, name, top(d.m), logText(d.m))
			}
			screen(d.what+" for "+name, d.m)
		}
		mod := m
		mod.reportError(errors.New("open " + filepath.Join(src, name) + ": permission denied"))
		screen("toast about "+name, mod)
		screen("log about "+name, send(t, mod, alt('l')))
	}

	for _, name := range hostileNames { // Copy Path tells the path copied
		next, _ := cursorTo(t, m, name).Update(alt('p'))
		if next.(model).notice == "" {
			t.Fatalf("no notice for Copy Path of %q", name)
		}
		screen("Copy Path notice for "+name, next.(model))
	}

	m.favorites = []string{base, filepath.Join(src, hostileNames[0])}
	m.drives = []string{"/run/media/user/" + hostileNames[2]}
	screen("favorites", send(t, m, alt('f')))

	// The drive picker: a disk's model and transport, a label, a type, a mount point, the
	// ssh hosts, its note and the power-off question.
	evil := `\u001b]0;pwned\u0007\u202e\u001b[2J`
	stick := strings.NewReplacer(`"label":"A"`, `"label":"A`+evil+`"`, `"model":"Stick"`, `"model":"Stick`+evil+`"`,
		`"fstype":"vfat"`, `"fstype":"v`+evil+`"`, `"tran":"usb"`, `"tran":"usb`+evil+`"`).Replace(stickJSON("u1", "/run/media/me/"+evil))
	(&fakeDrives{lsblk: []string{stick}}).install(t)
	sshHome(t, nil)
	drives := send(t, m, altF1)
	hostile := "x\x1b]0;pwned\x07\u202e\x1b[2J"
	drives = send(t, drives, sshHostsMsg{seq: drives.sshSeq, hosts: []sshHost{{Name: hostile, HostName: hostile, User: hostile, Port: hostile}}})
	if !strings.Contains(ansi.Strip(drives.render()), "pwned") {
		t.Fatalf("no hostile label:\n%s", ansi.Strip(drives.render()))
	}
	screen("drive picker", drives)
	if wide := send(t, drives, tea.WindowSizeMsg{Width: 240, Height: 30}); !strings.Contains(ansi.Strip(wide.render()), "/run/media/me/?]0;pwned") {
		t.Errorf("the mount point is not shown whole:\n%s", ansi.Strip(wide.render()))
	} else {
		screen("drive picker, wide", wide)
	}
	noted := picker(t, drives)
	noted.note = hostile
	drives.modals = []modal{noted}
	screen("drive picker note", drives)
	drives = send(t, pickerTo(t, drives, "v/dev/sdd1"), key('p'))
	if _, ok := top(drives).(confirmModal); !ok {
		t.Fatalf("no power-off question: %T, %q", top(drives), picker(t, drives).note)
	}
	screen("power-off question", drives)
	screen("drive picker on a host", pickerTo(t, send(t, drives, key('n')), "h"+hostile))

	// The Connect dialog: the config's hosts, a recent target (not one validRemotes keeps,
	// set by hand), what is pasted and its note, a host on the cursor.
	connect := send(t, m, alt('s'))
	connect = send(t, connect, sshHostsMsg{seq: connect.sshSeq, hosts: []sshHost{{Name: hostile, HostName: hostile, User: hostile, Port: hostile}}})
	connect.remotes = []savedRemote{{Host: hostile, User: hostile, Port: 22, Path: "/srv/" + hostile}}
	if !strings.Contains(ansi.Strip(connect.render()), "pwned") {
		t.Fatalf("no hostile host:\n%s", ansi.Strip(connect.render()))
	}
	screen("connect dialog", connect)
	screen("connect dialog on a recent target", send(t, connect, press(tea.KeyDown)))
	screen("connect dialog on a host", send(t, send(t, connect, press(tea.KeyDown)), press(tea.KeyDown)))
	screen("connect dialog, pasted", send(t, connect, tea.PasteMsg{Content: hostile + "/srv\x1b[2J"}))
	pasted := send(t, send(t, connect, tea.PasteMsg{Content: hostile}), press(tea.KeyEnter))
	if c, ok := top(pasted).(connectModal); !ok || c.note == "" {
		t.Fatalf("no note on a hostile host: %T", top(pasted))
	}
	screen("connect dialog note", pasted)
	synced := syncKeys(t, m) // Synchronize: the tops in the title, every name in the rows
	if n := len(syncPlanOf(t, synced).scan.entries); n != len(hostileNames)+1 {
		t.Fatalf("the plan has %d entries", n)
	}
	screen("sync plan", synced)
	all := send(t, synced, key('1'))
	for range hostileNames {
		screen("sync plan, a row and its detail", all)
		all = send(t, all, press(tea.KeyDown))
	}
	screen("sync question", send(t, all, press(tea.KeyEnter)))
	screen("quick search", send(t, m, tea.PasteMsg{Content: "\x1b]0;x\x07\u202e"}))

	// The tab strip names a tab after its directory.
	tabbed := send(t, goldenModel(t, 120, 8, fixtureHome(), "/home/user/projects", "/home/user/backup"), ctrl('t'))
	for _, name := range hostileNames {
		tabbed.tabs[sideLeft].saved[0].path = "/tmp/" + name
		if top, _, _ := strings.Cut(ansi.Strip(tabbed.render()), "\n"); !strings.HasPrefix(top, "┌─ 1 ") {
			t.Errorf("no tab strip for %q: %s", name, top)
		}
		screen("tab strip with "+name, tabbed)
	}

	// A folder's branch ([view] folder_branches) is drawn after its name, with and without
	// icons, in both modes, on the cursor and off it.
	heads := branchesFS()
	heads.heads["/code/twin"] = folderHead{ref: "\x1b[2J\u202e"}
	heads.heads["/code/website"] = folderHead{ref: hostileNames[0]}
	branched := withBranches(t, goldenModel(t, 120, 12, heads, "/code", "/elsewhere"))
	if !strings.Contains(ansi.Strip(branched.render()), "twin [?[2J?]") {
		t.Errorf("no hostile branch drawn:\n%s", ansi.Strip(branched.render()))
	}
	screen("folder branches", branched)
	screen("folder branch on the cursor", cursorTo(t, branched, "twin"))
	screen("folder branches, brief", send(t, branched, alt('t')))
	screen("folder branches with icons", withIcons(t, branched))

	// The user menu names what it acts on, and so does its question; its entries' titles
	// come from the config. None of it runs: the question is never answered.
	stubExec(t, func(*exec.Cmd) error { t.Error("a command ran"); return nil })
	m.cfg.Menu = []menuEntry{
		{Title: "title\x1b]0;pwned\x07\u202e", Key: "c", Command: "cat %f", Confirm: true},
		{Title: "all\x1b[2J", Key: "\u202e", Command: "ls %s", Confirm: true},
	}
	unselected := m
	unselected.leftPane.selected = map[string]fileID{} // m shares its selection with selected's
	for _, name := range hostileNames {
		menu := send(t, cursorTo(t, unselected, name), menuKey)
		if _, ok := top(menu).(menuModal); !ok {
			t.Fatalf("no user menu, top %T, log %v", top(menu), menu.errLog)
		}
		screen("user menu on "+name, menu)
		screen("user menu question for "+name, send(t, menu, press(tea.KeyEnter)))
	}
	selected.cfg.Menu = m.cfg.Menu
	question := send(t, send(t, selected, menuKey), key('\u202e'))
	if _, ok := top(question).(confirmModal); !ok {
		t.Errorf("no question for a selection, top %T", top(question))
	}
	screen("user menu question for a selection", question)

	// The find dialog names the folder searched; the results show each path below it, in
	// the rows, the status bar and the header (the folder and what was looked for).
	screen("find dialog", send(t, m, findKey))
	found := findFor(t, m, "")
	found = send(t, found, tea.WindowSizeMsg{Width: 240, Height: 30})
	if len(shownNames(found)) != len(hostileNames)+1 { // And the link
		t.Fatalf("found %q", shownNames(found))
	}
	screen("find results", found)
	screen("find results, brief", send(t, found, alt('t')))
	for _, name := range hostileNames {
		screen("find result "+name, resultTo(t, found, name))
	}
	// In a window a name with right-to-left letters is marked for the grid (bidi.go): the
	// marks are Twin's, around the name as safeText left it, and a name that carries marks
	// of its own, or the controls that turn text round, forges none. In the rows of both
	// modes, with icons, on the cursor, and as the paths of search results.
	hebrew := filepath.Join(base, "עברית")
	mkdirs(t, base, "עברית")
	// Their text has marks of its own, whole and cut short, in the 7-bit and the 8-bit
	// form, the controls that turn text round, and Hebrew, which Twin marks.
	const rtlText = "\x1b[2]שלום\x1b[0]\u202e text\n" +
		"עברית \x1b[2] ועוד, בלי סוף\n" +
		"\u009b2]שורה\u009b0] ועוד \u009b1]\n" +
		"latin \x1b[1]אבג\x1b[0 פתוח \x1b[\n" +
		"\u2067ימין\u2069 \u200fועוד\u200e (א) 12.\n"
	rtlNames := []string{"שלום\x1b[2]x\x1b[0].txt", "\x1b[0]א\u202eב\x1b[1].txt", "א\x1b]0;pwned\x07\x1b[2J.txt", "bad\xff\xfeש.txt", "c1\u009b2]ש\u009b0].txt", "tab\tש\nnewline.txt", "ש\u200f\u2067\u2069.txt"}
	for _, name := range rtlNames {
		if err := os.WriteFile(filepath.Join(hebrew, name), []byte(rtlText), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rtl := newTestModel(t, hebrew, dst)
	if len(rtl.leftPane.files) != len(rtlNames)+1 {
		t.Fatalf("listed %d entries, want %d", len(rtl.leftPane.files), len(rtlNames)+1)
	}
	// window checks m as screen does, and that the rows of the left pane hold want texts
	// marked: the names, or a search result's folders and name. The key bar's titles are
	// all fields; what else is marked (the header's folders, the status line's name, the
	// panel's borders and info's values) is checked by assertInertInWindow.
	window := func(where string, m model, want int) {
		t.Helper()
		screen(where, m)
		w := inWindow(m)
		fields := assertInertInWindow(t, where+", in a window", m)
		leftW, boxH := w.leftPane.boxSize()
		names := 0
		for y := 1; y < boxH-1; y++ {
			for _, f := range fields[y] {
				if f.X1 <= leftW {
					names++
				}
			}
		}
		if keys := len(w.keyBarHints()); names != want || keys == 0 || len(fields[w.height-1]) != keys {
			t.Errorf("%s: %d texts are marked in the left pane's rows, want %d; the key bar has %d fields for %d keys\n%q", where, names, want, len(fields[w.height-1]), keys, w.render())
		}
	}
	window("right-to-left names", rtl, len(rtlNames))
	window("right-to-left names, brief", send(t, rtl, alt('t')), len(rtlNames))
	window("right-to-left names with icons", withIcons(t, rtl), len(rtlNames))
	for _, name := range rtlNames {
		on := cursorTo(t, rtl, name)
		window("the cursor on "+name, on, len(rtlNames))
		// The file's text has marks of its own, and Hebrew: the panel and the viewer show
		// them as text, inside the marks Twin puts around each of its lines (bidi_doc.go),
		// and the names beside the panel stay marked.
		quick := send(t, on, ctrlQ)
		window("quick view of "+name, quick, len(rtlNames))
		viewer := send(t, on, press(tea.KeyF3))
		window("viewer on "+name, viewer, strings.Count(rtlText, "\n"))
		for where, m := range map[string]model{"quick view": quick, "the viewer": viewer, "the viewer, lines cut": send(t, viewer, key('w')), "the viewer, in hex": send(t, viewer, key('h'))} {
			w := inWindow(m)
			frame := w.render()
			lines := 0
			for _, row := range strings.Split(frame, "\n") {
				for _, part := range []string{"שלום?[0]? text", "ועוד, בלי סוף", "?2]שורה?0] ועוד ?1]", "?[1]אבג?[0 פתוח ?[", "?ימין? ?ועוד? (א) 12."} {
					if at := strings.Index(row, part); at >= 0 && strings.Contains(row[at:], sdsEnd) && sdsMark.MatchString(row[:at]) {
						lines++
					}
				}
			}
			if want := strings.Count(rtlText, "\n"); lines != want && where != "the viewer, in hex" || where == "the viewer, in hex" && lines != 0 {
				t.Errorf("%s of %s: %d of its lines are inside a mark, want %d:\n%q", where, name, lines, want, frame)
			}
		}
		window("info of "+name, send(t, on, ctrlL), len(rtlNames))
	}
	// Twin's text fields (bidi_input.go): what is pasted into one makes no mark. A field
	// keeps no ESC and no C1 control at all (textinput's sanitizing), so a mark's bytes are
	// left as text; the directional controls are refused or drawn as "?" where the field
	// is drawn made safe, and with them the paste is tried there. (The filter, the owner
	// dialog, the palette and the conflict dialog's new name draw their value as it is, in
	// twin-fm too, and so a directional control pasted there reaches the frame: not a
	// mark, and not this test's.)
	raw := []string{"the filter", "the owner dialog", "the palette", "the conflict dialog's new name"}
	for _, sc := range fieldScenes() {
		evil := "\x1b[2]שלום\x1b[0] \u009b2]עולם\u009b0] \x1b[1]x\x1b["
		if !slices.Contains(raw, sc.name) {
			evil += " \u202eא\u2067ב\u2069\u200f"
		}
		m := send(t, sc.open(t), tea.PasteMsg{Content: evil})
		screen("a field with marks pasted into it: "+sc.name, m)
		if v, ok := fieldValueOf(m); !ok || strings.ContainsAny(v, "\x1b\u009b") {
			t.Errorf("%s: the field's value is %+q", sc.name, v)
		}
	}
	for name, make := range shownScenes() {
		screen("a value drawn with no cursor: "+name, make(t))
	}
	results := send(t, findFor(t, newTestModel(t, base, dst), ""), tea.WindowSizeMsg{Width: 240, Height: 80})
	marked := 0 // The folders and names with a right-to-left letter: each a text of its own
	for _, shown := range shownNames(results) {
		for _, part := range strings.Split(shown, "/") {
			if rtl, _ := direction(safeText(part)); rtl { // As it is drawn: a name's own right-to-left mark is a "?"
				marked++
			}
		}
	}
	if marked < 2*len(rtlNames) || len(results.leftPane.files) > results.leftPane.listRows() {
		t.Fatalf("found %q, of which %d are in view", shownNames(results), results.leftPane.listRows())
	}
	window("right-to-left search results", results, marked)

	// The borders and the status line of a window mark what they show of a file too: a
	// branch, a tab's label, a link's target, info's values, a job's folders. Each with
	// right-to-left letters and marks of its own: Twin's marks are around it, its own are
	// text. (Every screen above was drawn as a window as well: see screen.)
	const forged = "שלום\x1b[2]x\x1b[0]\u202e\x1b]0;pwned\x07"
	const inert = "שלום?[2]x?[0]??]0;pwned?" // As safeText leaves it
	shows := func(where string, m model, wants ...string) {
		t.Helper()
		screen(where, m)
		raw := inWindow(m).render()
		for _, want := range wants {
			if !strings.Contains(raw, want) {
				t.Errorf("%s: no %q in the window's frame:\n%q", where, want, sgr.ReplaceAllString(raw, ""))
			}
		}
	}
	branch := send(t, rtl, tea.WindowSizeMsg{Width: 160, Height: 28})
	branch.leftPane.git = &gitStatus{Head: forged, Dirty: 2}
	shows("a right-to-left branch", branch, sdsRTL+inert+sdsEnd, sdsRTL+"עברית"+sdsEnd)
	tabbed = send(t, goldenModel(t, 160, 8, fixtureHome(), "/home/user/projects", "/home/user/backup"), ctrl('t'))
	tabbed.tabs[sideLeft].saved[0].path = "/tmp/" + forged
	shows("a right-to-left tab", tabbed, "1 "+sdsRTL+"שלום?[2]…") // Cut to a label's cells
	if err := os.Symlink("../"+forged+"/"+forged, filepath.Join(hebrew, "קישור")); err != nil {
		t.Fatal(err)
	}
	linked := send(t, cursorTo(t, newTestModel(t, hebrew, dst), "קישור"), tea.WindowSizeMsg{Width: 200, Height: 40})
	shows("the status line on a right-to-left link", linked, sdsRTL+"קישור"+sdsEnd+statusSep, "→ ../"+sdsRTL+inert+sdsEnd+"/"+sdsRTL+inert+sdsEnd)
	shows("info of a right-to-left link", send(t, linked, ctrlL), "Info: "+sdsRTL+"קישור"+sdsEnd, "../"+sdsRTL+inert+sdsEnd+"/"+sdsRTL+inert+sdsEnd)
	shows("quick view of a right-to-left link", send(t, linked, ctrlQ), "Quick view: "+sdsRTL+"קישור"+sdsEnd)
	shows("the viewer on a right-to-left name", send(t, cursorTo(t, linked, rtlNames[0]), press(tea.KeyF3)), sdsRTL+"שלום?[2]x?[0].txt"+sdsEnd)
	working := linked
	working.jobList = []jobInfo{
		{id: 1, kind: jobCopy, dest: "/mnt/" + forged, state: jobRunning, bytes: 1, totalBytes: 2, files: 1, totalFiles: 2, startedAt: goldenNow()},
		{id: 2, kind: jobSync, from: "/a/" + forged, dest: "/b/" + forged, state: jobRunning, startedAt: goldenNow()},
	}
	working.jobsAt = goldenNow()
	working.relayout()
	shows("jobs on right-to-left folders", working, "/mnt/"+sdsRTL+inert+sdsEnd, "/a/"+sdsRTL+inert+sdsEnd+" ", " /b/"+sdsRTL+inert+sdsEnd)

	odd := send(t, m, findKey)
	odd = send(t, odd, tea.PasteMsg{Content: "\x1b]0;x\x07\u202e"})
	screen("find dialog, typed", odd)
	odd = send(t, odd, press(tea.KeyEnter))
	screen("find results header", odd)

	// An archive of hostile member names, itself with a hostile name: its pane at the top
	// (with the note of what it left out), the header inside a hostile folder of it, every
	// member's row and status bar, a symlink member's hostile target, its quick view, info
	// and preview.
	folder := "in\x1b[2J\u202e"
	var members []tm
	for _, name := range hostileNames {
		members = append(members, tm{name: folder + "/" + name, body: "text\x1b]52;c;aGk=\x07 \x1b[2J"})
	}
	members = append(members, tm{name: folder + "/" + link, typ: tar.TypeSymlink, link: "t\x1b]52;c;cHduZWQ=\x07\u202e\r"},
		tm{name: "../up\x1b[2J", body: "x"})
	archive := "arch\x1b]0;pwned\x07\u202e.tar"
	writeArchive(t, dst, archive, tarBytes(t, uncompressed, members...))
	am := enterArchive(t, newTestModel(t, dst, src), archive)
	if _, ok := am.leftPane.source.(*archiveSource); !ok {
		t.Fatalf("archive not entered: %q", logText(am))
	}
	screen("archive pane", am)
	screen("log of the archive's note", send(t, am, alt('l')))
	am = send(t, cursorTo(t, am, folder), press(tea.KeyEnter))
	am = send(t, am, tea.WindowSizeMsg{Width: 240, Height: 30})
	if h := ansi.Strip(am.leftPane.view(&am.styles, am.listing())); !strings.Contains(h, "arch?]0;pwned??.tar:/in?[2J?") {
		t.Errorf("header without the archive and its folder:\n%s", h)
	}
	screen("archive folder of hostile names", am)
	for _, name := range append(slices.Clone(hostileNames), link) {
		at := cursorTo(t, am, name)
		screen("archive member "+name, at)
		screen("quick view of archive member "+name, send(t, at, ctrlQ))
		screen("info of archive member "+name, send(t, at, ctrlL))
		screen("viewer on archive member "+name, send(t, at, press(tea.KeyF3)))
	}

	// A plugin's reply: its notice in the status bar, its error in the toast and the log,
	// and the lines of its standard error in the log.
	for _, name := range hostileNames {
		noticed := m // Applied, not sent: the notice and the toast stay (toastDuration is 0)
		pluginDoneMsg{what: "Plugin \u202ex", notice: name}.apply(&noticed)
		if noticed.notice == "" {
			t.Fatal("no notice")
		}
		screen("plugin notice "+name, noticed)
		failed := m
		pluginDoneMsg{what: "Plugin x", err: withStderr(errors.New(name), tailOf(name+"\n"+name))}.apply(&failed)
		screen("plugin error "+name, failed)
		screen("log of a plugin error "+name, send(t, failed, alt('l')))
	}
	// A plugin's reply that moves the panes: a cursor on a hostile name, a selection of
	// hostile names with one not listed, and fields refused for hostile names and paths,
	// in the notice, the toast and the log.
	for _, name := range hostileNames {
		moved := m
		targets := [2]pluginTarget{moved.targetOf(moved.activePane(), true), moved.targetOf(moved.inactivePane(), true)}
		reply := pluginReply{Notice: name, Focus: asJSON(t, replyFocus{Name: name}),
			Select: asJSON(t, replySelect{Pane: "other", Names: []string{name, name + "\x1b[2J.gone"}}),
			Goto:   asJSON(t, replyGoto{Path: "rel\x1b]0;x\a" + name}), Reload: asJSON(t, name)}
		replied(pluginDoneMsg{what: "Plugin x", targets: targets}, reply, true).apply(&moved)
		if f, _ := moved.leftPane.cursorFile(); checkReplyName(name) == nil && f.Name != name {
			t.Errorf("the cursor is on %q, not %q", f.Name, name)
		}
		screen("plugin reply moving to "+name, moved)
		screen("log of a plugin reply moving to "+name, send(t, moved, alt('l')))
		refused := m
		reply = pluginReply{Focus: asJSON(t, replyFocus{Name: name + "/x"}), Select: asJSON(t, []replySelect{{Names: []string{"/" + name}}}),
			Goto: asJSON(t, map[string]any{"path": 1, "name": name})}
		replied(pluginDoneMsg{what: "Plugin x", targets: targets}, reply, true).apply(&refused)
		screen("plugin reply refused for "+name, refused)
	}
	// A plugin's title, help and needs (checkPlugins refuses such text, and the drawing does
	// not rely on it): the key bar, the palette, its note, and the help screen.
	for _, name := range hostileNames {
		odd := m
		odd.setActions(append([]action{{name: "plugin.x", title: name, help: name, group: groupPlugins, keys: []string{"f11"},
			enabled: func(*model) bool { return false }, needs: name, run: func(*model) tea.Cmd { return nil }}}, defaultActions()...))
		screen("key bar with a plugin "+name, odd)
		palette := send(t, odd, ctrl('p'))
		screen("palette with a plugin "+name, palette)
		screen("palette note of a plugin "+name, send(t, palette, press(tea.KeyEnter)))
		assertInert(t, "help with a plugin "+name, strings.Join(odd.helpLines(200), "\n"))
	}

	// The dialogs' values in a window (bidi.go): a name, a path, a host or a config's text
	// with right-to-left letters and marks of its own, in each dialog that draws one as a
	// value. Twin's marks are around it as safeText left it, and its own are text.
	const shown0 = "שלום?[2]x?[0].txt" // rtlNames[0], as it is drawn
	target := filepath.Join(base, "יעד")
	mkdirs(t, base, "יעד", "ניווט/"+forged)
	writeFiles(t, target, "old", rtlNames[0])
	big := func(m model) model { return send(t, m, tea.WindowSizeMsg{Width: 200, Height: 40}) }
	local := big(cursorTo(t, newTestModel(t, hebrew, target), rtlNames[0]))
	local.leftPane.selected = map[string]fileID{}
	clash := send(t, local, alt('c'))
	if _, ok := top(clash).(conflictModal); !ok {
		t.Fatalf("no conflict dialog: %T, log %q", top(clash), logText(clash))
	}
	shows("the conflict dialog on a right-to-left name", clash, "\x1b[1m"+sdsRTL+shown0+sdsEnd, sdsRTL+shown0+sdsEnd+" exists: ", "/"+sdsRTL+"עברית"+sdsEnd, "/"+sdsRTL+"יעד"+sdsEnd)
	shows("the conflict dialog's new name for a right-to-left name", send(t, clash, key('r')), "New name for "+sdsRTL+shown0+sdsEnd+":  ", "New name for "+sdsRTL+shown0+sdsEnd+": Enter renames") // In the box, and in the status line
	two := local
	two.leftPane.selected = map[string]fileID{} // Its own: local's stays empty
	for _, f := range two.leftPane.files {
		if f.Name == rtlNames[0] || f.Name == rtlNames[2] {
			two.leftPane.selected[f.Path] = f.ID
		}
	}
	shows("multi-rename of right-to-left names", send(t, two, ctrl('m')), "  "+sdsRTL+shown0+sdsEnd+" ", "→ "+sdsRTL+shown0+sdsEnd)
	shows("the pack dialog on a right-to-left name", runAction(t, local, "pack"), "Pack "+sdsRTL+shown0+sdsEnd+" into ", "/"+sdsRTL+"יעד"+sdsEnd)
	shows("the owner dialog on a right-to-left name", runAction(t, local, "chown"), "Owner of "+sdsRTL+shown0+sdsEnd)
	shows("the permissions dialog on a right-to-left name", runAction(t, local, "chmod"), "Permissions of "+sdsRTL+shown0+sdsEnd)
	shows("the find dialog below a right-to-left folder", send(t, local, findKey), "/"+sdsRTL+"עברית"+sdsEnd)
	faves := local
	faves.favorites = []string{"/srv/" + forged, "/srv/" + forged + "/" + forged}
	faves = send(t, faves, alt('f'))
	faves.drives = []string{"/run/media/user/" + forged} // Opening read the mounts again
	shows("favorites with right-to-left paths", faves, "> /srv/"+sdsRTL+inert+sdsEnd, "  /srv/"+sdsRTL+inert+sdsEnd+"/"+sdsRTL+inert+sdsEnd, "/run/media/user/"+sdsRTL+inert+sdsEnd)
	walked := big(newTestModel(t, filepath.Join(base, "ניווט"), target))
	walked = runAction(t, send(t, cursorTo(t, walked, forged), press(tea.KeyEnter)), "history")
	shows("the history of right-to-left folders", walked, "/"+sdsRTL+"ניווט"+sdsEnd+"/"+sdsRTL+inert+sdsEnd+" •", "/"+sdsRTL+"ניווט"+sdsEnd+"\x1b")
	panel := runAction(t, local, "jobs")
	panel.jobList = []jobInfo{{id: 1, kind: jobCopy, title: "Copy " + forged + " to /mnt/" + forged, dest: "/mnt/" + forged, state: jobRunning, bytes: 1, totalBytes: 2, files: 1, totalFiles: 2,
		startedAt: goldenNow(), current: forged + "/" + forged}}
	panel.jobsAt = goldenNow()
	panel.relayout()
	shows("the jobs panel on a right-to-left entry", panel, "  "+sdsRTL+inert+sdsEnd+"/"+sdsRTL+inert+sdsEnd)
	evilStick := strings.NewReplacer(`"label":"A"`, `"label":"שלום`+evil+`"`, `"model":"Stick"`, `"model":"שלום`+evil+`"`).Replace(stickJSON("u1", "/run/media/me/שלום"+evil))
	(&fakeDrives{lsblk: []string{evilStick}}).install(t)
	const evilShown = "שלום?]0;pwned???[2J" // "שלום" and evil, as they are drawn
	sticks := send(t, local, altF1)
	sticks = send(t, sticks, sshHostsMsg{seq: sticks.sshSeq, hosts: []sshHost{{Name: forged, HostName: forged, User: forged, Port: "22"}}})
	shows("the drive picker with right-to-left labels", sticks, "⏏ "+sdsRTL+evilShown+sdsEnd, "/run/media/me/"+sdsRTL+evilShown+sdsEnd, "  "+sdsRTL+evilShown+sdsEnd+"  ",
		"  "+sdsRTL+inert+sdsEnd+"  ", sdsRTL+inert+sdsEnd+"@"+sdsRTL+inert+sdsEnd+":22")
	bare := local
	bare.drives = []string{"/mnt/" + forged}
	bare.driveList = driveListing{read: true, noLsblk: true}
	bare = send(t, bare, altF1)
	bare.drives, bare.driveList = []string{"/mnt/" + forged}, driveListing{read: true, noLsblk: true}
	shows("the drive picker's mount points without lsblk", bare, "> /mnt/"+sdsRTL+inert+sdsEnd)
	remote := send(t, local, alt('s'))
	remote = send(t, remote, sshHostsMsg{seq: remote.sshSeq, hosts: []sshHost{{Name: forged, HostName: forged, User: forged}}})
	remote.remotes = []savedRemote{{Host: forged, User: forged, Path: "/srv/" + forged}}
	shows("the connect dialog with right-to-left hosts", remote, "  "+sdsRTL+inert+sdsEnd+"@"+sdsRTL+inert+sdsEnd+"  ", "/srv/"+sdsRTL+inert+sdsEnd, "  "+sdsRTL+inert+sdsEnd+"  ")
	// The line under the field wraps around its target and its folder: each line's marks
	// are whole, and the folder goes on from the line before.
	shows("the connect dialog's line on a right-to-left target", send(t, remote, press(tea.KeyDown)),
		"Enter connects to "+sdsRTL+inert+sdsEnd+"@"+sdsRTL+inert+sdsEnd+",", "/srv/"+sdsRTL+inert+sdsEnd+"\x1b[m")
	shows("the connect dialog's line, wrapped in its texts", send(t, send(t, remote, press(tea.KeyDown)), tea.WindowSizeMsg{Width: 90, Height: 30}), sdsRTL+"שלום?[2]x?[0]??]0;p")
	menus := local
	menus.cfg.Menu = []menuEntry{{Title: forged, Key: "ש", Command: "true"}, {Title: "x", Key: "b", Command: "true %f"}}
	shows("the user menu with right-to-left titles", send(t, menus, menuKey), "on "+sdsRTL+shown0+sdsEnd, "> "+sdsRTL+"ש"+sdsEnd+"  "+sdsRTL+inert+sdsEnd)
	plugged := local
	plugged.setActions(append([]action{{name: "plugin.x", title: forged, help: forged + " " + forged, group: groupPlugins, keys: []string{"ש", "f11"},
		run: func(*model) tea.Cmd { return nil }}}, defaultActions()...))
	shows("the palette with a right-to-left plugin", send(t, plugged, ctrl('p')), sdsRTL+inert+sdsEnd+" ", sdsLTR+"ש F11"+sdsEnd, sdsRTL+inert+" "+inert+sdsEnd)
	shows("the help with a right-to-left plugin", send(t, send(t, plugged, press(tea.KeyF1)), press(tea.KeyEnd)), sdsLTR+"ש F11"+sdsEnd, sdsRTL+inert+" "+inert+sdsEnd)
	plan := syncKeys(t, local)
	if _, ok := top(plan).(syncModal); !ok {
		t.Fatalf("no plan: %T, log %q", top(plan), logText(plan))
	}
	shows("the sync plan of right-to-left names", send(t, plan, key('1')), sdsRTL+shown0+sdsEnd+" ", "/"+sdsRTL+"עברית"+sdsEnd+" ", "/"+sdsRTL+"יעד"+sdsEnd)
	// A sentence with such a name in it is not marked: a question, a notice, the log.
	asked := send(t, local, delKey)
	screen("a question about a right-to-left name", asked)
	if raw := inWindow(asked).render(); !strings.Contains(raw, shown0+"? (y/n)") || strings.Contains(raw, shown0+sdsEnd+"? (y/n)") {
		t.Errorf("the question is not a sentence left as it is:\n%q", raw)
	}
}

// Drawing a name safely never changes it: operations act on the real file.
func TestHostileNamesStayRealForOperations(t *testing.T) {
	base := t.TempDir()
	mkdirs(t, base, "src", "dst")
	src, dst := filepath.Join(base, "src"), filepath.Join(base, "dst")
	for _, name := range hostileNames {
		if err := os.WriteFile(filepath.Join(src, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := newTestModel(t, src, dst)
	for _, name := range hostileNames {
		m = send(t, cursorTo(t, m, name), alt('c'))
		if got := readFile(t, filepath.Join(dst, name)); got != name {
			t.Errorf("copy of %q: %q", name, got)
		}
		m = send(t, cursorTo(t, m, name), delKey)
		m = send(t, m, key('y'))
		if _, err := os.Lstat(filepath.Join(src, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("delete of %q: %v", name, err)
		}
	}
	if len(m.errLog) > 0 {
		t.Errorf("errors: %v", m.errLog)
	}
}
