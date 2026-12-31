package twin

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

// An action is one of Twin's commands. Its keys run it, and the F-key bar, the help screen
// (F1), the command palette and the shortcut table in DOCUMENTATION.md are generated from
// the list of actions, as are the keymaps of the config.
type action struct {
	name  string   // Identifier, for keymaps in the config: "copy"
	title string   // Label in the key bar and the palette: "Copy"
	help  string   // What it does, for the help screen, the palette and the documentation
	group string   // Heading it comes under on the help screen; see helpGroups
	keys  []string // Keys that run it, as tea.Key.String spells them; the first is its main one
	// enabled reports whether the action has anything to act on now; nil means it always
	// has. The keys of a disabled action do nothing.
	enabled func(m *model) bool
	// needs says what enabled wants, for the palette to tell why the action does not run:
	// "View needs a file under the cursor". Set with enabled, and only then.
	needs string
	// run performs the action. Call do instead, which runs it only while it is enabled.
	run func(m *model) tea.Cmd
}

// do runs a on m if it is enabled.
func (a action) do(m *model) tea.Cmd {
	if !a.available(m) {
		return nil
	}
	if isPluginGuarded(a.name) && m.pluginJustMoved() {
		return m.notify(pluginHeldNotice)
	}
	m.activePane().endTyping() // An action ends the quick search, so it never outlives its entry
	return a.run(m)
}

// defaultActions returns every action with its default keys, in the order of the
// documentation and the palette. The F-key bar shows its keys in F-key order, but on a
// terminal too narrow for all of them it keeps the ones listed first: Quit, Help and the
// palette, which leads to everything else.
func defaultActions() []action {
	return []action{
		{name: "quit", title: "Quit", help: "Quit; asks first while jobs run", group: groupTwin, keys: []string{"alt+q", "f10", "ctrl+c"}, run: (*model).quit},
		{name: "help", title: "Help", help: "Show every key", group: groupTwin, keys: []string{"f1"}, run: opens(helpModal{})},
		{name: "palette", title: "Palette", help: "Command palette: find any action by name and run it", group: groupTwin, keys: []string{"ctrl+p", "f9"}, run: (*model).openPalette},
		{name: "switch_pane", title: "Switch Pane", help: "Switch the active pane; with Quick View or Info on, move the keyboard to it, to scroll it, and back", group: groupPanes, keys: []string{"tab"}, run: (*model).switchPane},
		{name: "preview", title: "View", help: "View the file or folder under the cursor", group: groupFiles, keys: []string{"alt+v", "f3"}, enabled: onViewable, needs: "a file or folder under the cursor", run: (*model).preview},
		{name: "edit", title: "Edit", help: "Edit the file under the cursor with $VISUAL, else $EDITOR, else vi; both panes are read again after", group: groupFiles, keys: []string{"alt+e", "f4"}, enabled: onFile, needs: "a file under the cursor", run: (*model).edit},
		{name: "edit_split", title: "Edit Split", help: "Edit the file under the cursor in a new tmux or zellij pane; Twin keeps running and rereads the panes as files change", group: groupFiles, enabled: onFile, needs: "a file under the cursor", run: (*model).editSplit},
		{name: "copy", title: "Copy", help: "Copy to the other pane", group: groupFiles, keys: []string{"alt+c", "f5"}, enabled: hasTargets, needs: needsTargets, run: func(m *model) tea.Cmd { return m.transfer(false) }},
		{name: "move", title: "Move", help: "Move to the other pane", group: groupFiles, keys: []string{"alt+m", "f6"}, enabled: hasTargets, needs: needsTargets, run: func(m *model) tea.Cmd { return m.transfer(true) }},
		{name: "rename", title: "Rename", help: "Rename the entry under the cursor in place; with two or more selected, Multi-Rename", group: groupFiles, keys: []string{"shift+f6", "alt+r"}, enabled: hasTargets, needs: needsTargets, run: (*model).renameTargets},
		{name: "multi_rename", title: "Multi-Rename", help: "Rename many entries by a pattern ([N] name, [E] extension, [C] counter, find and replace, case), with a table of the new names first; Ctrl+M needs the Kitty keyboard protocol, elsewhere use Rename on two or more selected", group: groupFiles, keys: []string{"ctrl+m"}, enabled: hasTargets, needs: needsTargets, run: (*model).multiRenameTargets},
		{name: "find", title: "Find", help: "Find files by name and content below the active pane's folder; the results are a panel to view, edit, copy out or trash from, and Enter goes to a file", group: groupFiles, keys: []string{"alt+f7", "alt+/"}, run: (*model).openFind},
		{name: "mkdir", title: "MkDir", help: "Create a folder in the active pane", group: groupFiles, keys: []string{"alt+n", "f7"}, run: (*model).newFolder},
		{name: "new_file", title: "New File", help: "Create an empty file in the active pane, never over an existing one, and edit it", group: groupFiles, keys: []string{"shift+f4"}, run: (*model).newFile},
		{name: "chmod", title: "Permissions", help: "Change the permissions of the selection or the entry under the cursor, optionally of everything inside, folders and files apart (not undone)", group: groupFiles, enabled: hasTargets, needs: needsTargets, run: (*model).chmodTargets},
		{name: "chown", title: "Owner", help: "Change the owner and group of the selection or the entry under the cursor, optionally of everything inside (not undone)", group: groupFiles, enabled: hasTargets, needs: needsTargets, run: (*model).chownTargets},
		{name: "symlink", title: "Symlink", help: "Make a symlink in the other pane's folder to the entry under the cursor, or to each selected one; never over an existing name", group: groupFiles, enabled: hasTargets, needs: needsTargets, run: func(m *model) tea.Cmd { return m.linkTargets(linkSymbolic) }},
		{name: "symlink_relative", title: "Relative Symlink", help: "Make a symlink holding the relative path, in the other pane's folder, to the entry under the cursor or each selected one", group: groupFiles, enabled: hasTargets, needs: needsTargets, run: func(m *model) tea.Cmd { return m.linkTargets(linkRelative) }},
		{name: "hardlink", title: "Hard Link", help: "Make a hard link in the other pane's folder to the file under the cursor or each selected one; same filesystem only, never a folder", group: groupFiles, enabled: hasTargets, needs: needsTargets, run: func(m *model) tea.Cmd { return m.linkTargets(linkHard) }},
		{name: "pack", title: "Pack", help: "Pack the selection or the entry under the cursor into a new archive (zip, tar.gz, tar.zst or tar) in the other pane's folder; never over an existing name", group: groupFiles, keys: []string{"alt+f5"}, enabled: hasTargets, needs: needsTargets, run: (*model).packTargets},
		{name: "trash", title: "Trash", help: fmt.Sprintf("Move to the trash; asks first for more than %d items", trashAskAbove), group: groupFiles, keys: []string{"f8", "delete"}, enabled: hasTargets, needs: needsTargets, run: (*model).trashTargets},
		{name: "trash_ask", title: "Trash (Ask)", help: "Move to the trash after asking, always: Alt+D, which Esc then d arrives as; vim's d, so that dd asks once (the second d answers nothing)", group: groupFiles, keys: []string{"alt+d"}, enabled: hasTargets, needs: needsTargets, run: (*model).trashAsking},
		{name: "delete_permanently", title: "Delete", help: "Delete permanently, after asking", group: groupFiles, keys: []string{"shift+f8", "shift+delete"}, enabled: hasTargets, needs: needsTargets, run: (*model).deleteTargets},
		{name: "undo", title: "Undo", help: "Undo the last move, rename, trash, new folder or links made, after asking", group: groupFiles, keys: []string{"ctrl+z"}, run: (*model).undoLast},
		{name: "restore", title: "Restore", help: "In the trash: put the items back where they were", group: groupFiles, keys: []string{"alt+z"}, enabled: inTrashPane, needs: "items in the trash pane", run: (*model).restoreTargets},
		{name: "empty_trash", title: "Empty Trash", help: "Delete everything in the trash for good, after asking", group: groupFiles, run: (*model).emptyTrash},
		{name: "copy_path", title: "Copy Path", help: "Copy the full path to the clipboard", group: groupFiles, keys: []string{"alt+p"}, enabled: onEntry, needs: "an entry under the cursor", run: (*model).copyPath},
		{name: "select", title: "Select", help: "Select or deselect the entry under the cursor, then move down", group: groupFiles, keys: []string{"insert"}, enabled: onEntry, needs: "an entry under the cursor", run: (*model).toggleSelection},
		{name: "folder_size", title: "Folder Size", help: "Count the size of the folder under the cursor, or count it again", group: groupFiles, keys: []string{"space"}, enabled: onCountable, needs: "a local folder under the cursor (not a symlink)", run: (*model).folderSize},
		{name: "size_all", title: "Size All Folders", help: "Count the size of every folder shown: files once however many hard links they have, symlinks not followed, other filesystems not entered", group: groupFiles, run: (*model).sizeAll},
		{name: "select_group", title: "Select Group", help: "Select the files shown that match a pattern like *.go (folders: end it with /)", group: groupFiles, keys: []string{"+"}, run: (*model).selectGroup},
		{name: "unselect_group", title: "Unselect Group", help: "Deselect the files shown that match a pattern like *.go (folders: end it with /)", group: groupFiles, keys: []string{"-"}, run: (*model).unselectGroup},
		{name: "invert_selection", title: "Invert Selection", help: "Invert the selection of the files shown; folders keep theirs", group: groupFiles, keys: []string{"*"}, run: (*model).invertSelection},
		{name: "select_extension", title: "Select by Extension", help: "Select the files shown with the extension of the file under the cursor", group: groupFiles, enabled: onFile, needs: "a file under the cursor", run: (*model).selectByExtension},
		{name: "select_same", title: "Select Same as Other Pane", help: "Select the entries shown whose names the other pane has too", group: groupFiles, run: (*model).selectSameAsOther},
		{name: "compare", title: "Compare", help: "Compare the panes: replace both selections with what the other side lacks, the newer of two files and files that differ in size (times within 2 s count as equal); folders are not entered", group: groupFiles, keys: []string{"shift+f2"}, run: (*model).compareDirs},
		{name: connectAction, title: "SFTP Connect", help: "Show a remote folder over SFTP in the active pane: type [user@]host[:port][/path] or pick a recent target or a host of ~/.ssh/config; ssh does the login (your config, agent and keys), and Ctrl+T logs in in the terminal when it needs to ask. Files there can be viewed, copied both ways, renamed and deleted for good; Esc at / comes back", group: groupFiles, keys: []string{"alt+s"}, run: (*model).openConnect},
		{name: "sync_dirs", title: "Synchronize Directories", help: "Compare the panes' folders as whole trees (name, size, time; contents on request) and show a plan of what to copy which way, to edit and run; deleting is opt-in and goes to the trash", group: groupFiles, run: (*model).syncDirs},
		{name: "user_menu", title: "Menu", help: "User menu: run a shell command of the config's [[menu]] entries on the file under the cursor, the selection or the panes' directories; both panes are read again after", group: groupFiles, keys: []string{"f2"}, run: (*model).openUserMenu},
		{name: "shell", title: "Shell", help: "Run your shell ([shell] program, else $SHELL) in the active pane's folder; exit it to come back, and both panes are read again", group: groupFiles, keys: []string{"ctrl+o"}, run: (*model).runShell},
		{name: "shell_split", title: "Shell Split", help: "Run your shell in a new tmux or zellij pane, in the active pane's folder; Twin keeps running and rereads the panes as files change", group: groupFiles, run: (*model).shellSplit},
		{name: "command_line", title: "Command", help: "Command line: type a line for your shell and run it in the active pane's folder (a plain cd moves the pane); Ctrl+Up and Ctrl+Down go through the history, Esc keeps the line for later. \":\" opens it while the quick search is empty", group: groupFiles, keys: []string{":", "alt+x"}, run: (*model).openCmdline},
		{name: "insert_names", title: "Insert Names", help: "Type the names of the selected entries, or of the entry under the cursor, at the command line's cursor, quoted for your shell (full paths on the trash and search results); opens the command line", group: groupFiles, keys: []string{"alt+enter"}, run: insertInto(insertNames)},
		{name: "insert_menu", title: "Insert Menu", help: "On the command line, a menu of what to type at its cursor: p the active pane's folder, P (or Ctrl+P) the other pane's, t the names of the selection, T their full paths, n the name under the cursor; opens the command line", group: groupFiles, keys: []string{"ctrl+x"}, run: (*model).openInsertMenu},
		{name: "insert_paths", title: "Insert Paths", help: "Type the full paths of the selected entries, or of the entry under the cursor, at the command line's cursor, quoted for your shell", group: groupFiles, run: insertInto(insertPaths)},
		{name: "insert_dir", title: "Insert Folder", help: "Type the active pane's folder at the command line's cursor, quoted for your shell", group: groupFiles, run: insertInto(insertDir)},
		{name: "insert_other_dir", title: "Insert Other Folder", help: "Type the other pane's folder at the command line's cursor, quoted for your shell", group: groupFiles, run: insertInto(insertOtherDir)},
		{name: "command_history", title: "Command History", help: "The command line's history, newest first: Enter puts a line on the command line to edit or run", group: groupFiles, run: (*model).openCmdHistory},
		{name: "favorites", title: "Favorites", help: "Favorites, drives and the directories visited most", group: groupPlaces, keys: []string{"alt+f", "ctrl+\\"}, run: (*model).openFavorites},
		{name: drivesLeftAction, title: "Left Drives", help: "Drive picker for the left pane: go to a drive, mount, unmount or power it off, or pick an ssh host (Alt+F1 may be taken by the desktop: use the palette)", group: groupPlaces, keys: []string{"alt+f1"}, run: func(m *model) tea.Cmd { return m.openDrives(sideLeft) }},
		{name: drivesRightAction, title: "Right Drives", help: "Drive picker for the right pane, as Left Drives (Alt+F2 may be taken by the desktop: use the palette)", group: groupPlaces, keys: []string{"alt+f2"}, run: func(m *model) tea.Cmd { return m.openDrives(sideRight) }},
		{name: "add_favorite", title: "Add Fav", help: "Add a directory to the favorites", group: groupPlaces, keys: []string{"alt+a"}, run: (*model).addFavorite},
		{name: "sync_panes", title: "Sync Panes", help: "Sync panes: open the active pane's directory in the other pane", group: groupPanes, keys: []string{"alt+i"}, run: (*model).syncPanes},
		{name: "swap_panes", title: "Swap Panes", help: "Swap the two panes, each side's tabs with them; the keyboard stays with the pane it was on", group: groupPanes, run: (*model).swapPanes},
		{name: "open_in_other", title: "Open in Other", help: "Open the directory under the cursor in the other pane", group: groupPanes, keys: []string{"alt+o"}, enabled: onDirectory, needs: "a directory under the cursor", run: (*model).openInOther},
		{name: "back", title: "Back", help: "Go back to the directory the active pane was in before", group: groupPanes, keys: []string{"alt+left", "alt+y"}, enabled: canGoBack, needs: "an earlier directory in the pane's history", run: (*model).goBack},
		{name: "forward", title: "Forward", help: "Go forward again, after Back", group: groupPanes, keys: []string{"alt+right", "alt+u"}, enabled: canGoForward, needs: "a later directory in the pane's history", run: (*model).goForward},
		{name: "parent", title: "Parent", help: "Go to the parent folder, as Enter on \"..\" does; at the top of the trash, search results, an archive or an SFTP pane, leave it", group: groupPanes, enabled: hasParent, needs: "a parent folder", run: (*model).goParent},
		{name: "history", title: "History", help: "The active pane's directory history, newest first: go to any of them", group: groupPanes, keys: []string{"alt+h"}, enabled: hasHistory, needs: "a directory in the pane's history", run: (*model).openHistory},
		{name: "new_tab", title: "New Tab", help: "Open a new tab in the active pane, on its directory", group: groupPanes, keys: []string{"ctrl+t"}, run: (*model).newTab},
		{name: "close_tab", title: "Close Tab", help: "Close the active pane's tab and show the next one; the last tab stays", group: groupPanes, keys: []string{"ctrl+w"}, enabled: hasTabs, needs: "two or more tabs in the active pane", run: (*model).closeTab},
		{name: "next_tab", title: "Next Tab", help: "Show the active pane's next tab (Ctrl+Tab needs the Kitty keyboard protocol; elsewhere it is Tab)", group: groupPanes, keys: []string{"ctrl+tab", "alt+pgdown"}, enabled: hasTabs, needs: "two or more tabs in the active pane", run: func(m *model) tea.Cmd { return m.cycleTab(1) }},
		{name: "previous_tab", title: "Previous Tab", help: "Show the active pane's previous tab (Ctrl+Shift+Tab needs the Kitty keyboard protocol)", group: groupPanes, keys: []string{"ctrl+shift+tab", "alt+pgup"}, enabled: hasTabs, needs: "two or more tabs in the active pane", run: func(m *model) tea.Cmd { return m.cycleTab(-1) }},
		{name: "quick_view", title: "Quick View", help: "Show in place of the other pane the start of the file under the cursor, or what a folder holds, as the cursor moves; again to show the pane", group: groupPanes, keys: []string{"ctrl+q"}, run: func(m *model) tea.Cmd { return m.togglePanel(panelQuick) }},
		{name: "info", title: "Info", help: "Show in place of the other pane the details of the entry under the cursor: size, mode, owner, times, filesystem, type; again to show the pane", group: groupPanes, keys: []string{"ctrl+l"}, run: func(m *model) tea.Cmd { return m.togglePanel(panelInfo) }},
		{name: "jobs", title: "Jobs", help: "Jobs panel: progress; pause, resume or cancel a job, read its errors", group: groupTwin, keys: []string{"alt+j"}, run: opens(jobsModal{})},
		{name: "error_log", title: "Log", help: "Error log", group: groupTwin, keys: []string{"alt+l"}, run: opens(logModal{})},
		{name: "listing_mode", title: "Brief/Full", help: "Switch the active pane between Full mode (size, age, permissions) and Brief mode (names in columns)", group: groupPanes, keys: []string{"alt+t"}, run: (*model).toggleListingMode},
		{name: "reread", title: "Reread", help: "Read the active pane's directory and its git status again", group: groupPanes, keys: []string{"ctrl+r"}, run: (*model).reread},
		{name: "sort_name", title: "Sort by Name", help: "Sort the active pane by name; again to reverse", group: groupPanes, keys: []string{"ctrl+f3"}, run: sortAction(sortName)},
		{name: "sort_ext", title: "Sort by Extension", help: "Sort the active pane by extension; again to reverse", group: groupPanes, keys: []string{"ctrl+f4"}, run: sortAction(sortExt)},
		{name: "sort_time", title: "Sort by Time", help: "Sort the active pane by modification time, newest first; again to reverse", group: groupPanes, keys: []string{"ctrl+f5"}, run: sortAction(sortTime)},
		{name: "sort_size", title: "Sort by Size", help: "Sort the active pane by size, biggest first; again to reverse", group: groupPanes, keys: []string{"ctrl+f6"}, run: sortAction(sortSize)},
		{name: "toggle_hidden", title: "Hidden Files", help: "Show or hide the hidden files (dotfiles) in the active pane", group: groupPanes, keys: []string{"alt+."}, run: (*model).toggleHidden},
		{name: "filter", title: "Filter", help: "Filter the active pane: show only the names that contain the text, or match a pattern like *.go; Esc clears it", group: groupPanes, keys: []string{"ctrl+f"}, run: (*model).openFilter},
		{name: "quick_search", title: "Quick Search", help: "Start the quick search: the keys typed next go to it, even those an action has, until Esc, Backspace on an empty search or a move", group: groupPanes, run: (*model).startSearch},
		{name: "cursor_down", title: "Cursor Down", help: "Move the cursor down an entry, as Down does", group: groupPanes, run: cursorAction(func(p *pane) { p.cursorBy(1) })},
		{name: "cursor_up", title: "Cursor Up", help: "Move the cursor up an entry, as Up does", group: groupPanes, run: cursorAction(func(p *pane) { p.cursorBy(-1) })},
		{name: "cursor_top", title: "First Entry", help: "Move the cursor to the first entry, as Home does", group: groupPanes, run: cursorAction(func(p *pane) { p.cursor = 0 })},
		{name: "cursor_bottom", title: "Last Entry", help: "Move the cursor to the last entry, as End does", group: groupPanes, run: cursorAction(func(p *pane) { p.cursorBy(len(p.files)) })},
		{name: "half_page_down", title: "Half Page Down", help: "Move the cursor down half the entries the pane shows", group: groupPanes, run: cursorAction(func(p *pane) { p.cursorBy(max(p.pageSize()/2, 1)) })},
		{name: "half_page_up", title: "Half Page Up", help: "Move the cursor up half the entries the pane shows", group: groupPanes, run: cursorAction(func(p *pane) { p.cursorBy(-max(p.pageSize()/2, 1)) })},
		{name: "open", title: "Open", help: "Open the entry under the cursor, as Enter does: a folder is entered, a file opened", group: groupPanes, enabled: onEntry, needs: "an entry under the cursor", run: (*model).openEntry},
	}
}

// The groups of the help screen, in its order.
const (
	groupFiles  = "Files"
	groupPanes  = "Panes"
	groupPlaces = "Favorites and drives"
	groupTwin   = "Twin"
	// groupPlugins are the [[plugin]] entries of the config (plugin.go).
	groupPlugins = "Plugins"
)

// helpGroups are the groups the help screen lists actions under, in its order.
var helpGroups = []string{groupFiles, groupPanes, groupPlaces, groupTwin, groupPlugins}

// needsTargets is what copy, move, trash and delete need.
const needsTargets = "selected files, or a file or folder under the cursor"

// setActions gives m its actions, and the keymap that maps each of their keys to the action
// it runs. The two are only ever set together, so they always agree.
// In a Session's window the splits of a terminal multiplexer never run (windowActions).
func (m *model) setActions(actions []action) {
	if m.inWindow() {
		actions = windowActions(actions)
	}
	m.actions = actions
	m.keymap = make(map[string]action)
	for _, a := range actions {
		for _, k := range a.keys {
			m.keymap[k] = a
		}
	}
}

// inWindow reports whether this is Twin in a Session's window, in use while the programs it
// runs in terminals run, rather than twin-fm, which waits for them.
func (m *model) inWindow() bool { return m.onScreen.on }

// windowActions is actions for a Session's window, which is a pane of no terminal
// multiplexer, wherever the program was started from: the splits are disabled.
func windowActions(actions []action) []action {
	actions = slices.Clone(actions)
	for i, a := range actions {
		if a.name == "shell_split" || a.name == "edit_split" {
			actions[i].enabled = func(*model) bool { return false }
			actions[i].needs = "a terminal multiplexer (tmux or zellij) around Twin, which a window has not"
		}
	}
	return actions
}

// keyOf returns the main key (the first) of the action called name, or "" if it has no
// key.
func (m *model) keyOf(name string) string {
	for _, a := range m.actions {
		if a.name == name && len(a.keys) > 0 {
			return a.keys[0]
		}
	}
	return ""
}

// keyLabel spells a Bubble Tea key string the way the help, the palette and the
// documentation do: "alt+c" becomes "Alt+C", "f10" "F10" and "pgdown" "PgDn". A character
// on its own is the one typed, so that "g" and "G" stay apart.
func keyLabel(key string) string {
	if utf8.RuneCountInString(key) == 1 {
		return key
	}
	parts := strings.Split(key, "+")
	for i, p := range parts {
		switch p {
		case "":
		case "pgup":
			parts[i] = "PgUp"
		case "pgdown":
			parts[i] = "PgDn"
		default:
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, "+")
}

// keysLabel spells all the keys of a, separated by spaces: "Alt+C F5".
func keysLabel(a action) string {
	labels := make([]string, len(a.keys))
	for i, k := range a.keys {
		labels[i] = keyLabel(k)
	}
	return strings.Join(labels, " ")
}

// available reports whether a can run now; see action.enabled.
func (a action) available(m *model) bool {
	return a.enabled == nil || a.enabled(m)
}

// keyRuns reports whether key runs the action called name, for a modal to close on the key
// that opened it. A key that types never does: in a modal it types, or keeps the modal's own
// meaning, even when the config gave it to the action (palette = ["p"]).
func (m *model) keyRuns(key tea.KeyPressMsg, name string) bool {
	k := key.String()
	a, ok := m.keymap[k]
	return ok && a.name == name && !typesText(k)
}

// searchKeys are keys that edit the quick search while it has text, as typing does, even
// when an action has them: Delete trashes only while the search is empty.
var searchKeys = []string{"delete"}

// runKey runs the action bound to key, if it is enabled; ok is false when no action is, or
// when the key goes to the quick search. A key that types (typesText: +, -, *, a letter
// the config gave an action) runs its action only while the quick search is empty; once
// the search has text, it types into it, as do the searchKeys.
func (m *model) runKey(key tea.KeyPressMsg) (_ tea.Cmd, ok bool) {
	k := key.String()
	a, ok := m.keymap[k]
	if !ok || (m.activePane().typing() && (typesText(k) || slices.Contains(searchKeys, k))) {
		return nil, false
	}
	// A bound key ends a Shift range even when its action is disabled and does nothing,
	// as every key but Shift+Up/Down does.
	m.activePane().ranging = rangeNone
	return a.do(m), true
}

// Conditions for action.enabled, on the active pane.

func onEntry(m *model) bool {
	_, ok := m.activePane().cursorFile()
	return ok
}

// onViewable: the cursor is on an entry other than "..": a file, or a folder (its tree).
func onViewable(m *model) bool {
	f, ok := m.activePane().cursorFile()
	return ok && !f.IsParent
}

func onFile(m *model) bool {
	f, ok := m.activePane().cursorFile()
	return ok && !f.IsDir
}

// onCountable: the cursor is on a folder whose size Space can count, a local one that is
// not a symlink and not "..".
func onCountable(m *model) bool {
	p := m.activePane()
	f, ok := p.cursorFile()
	return ok && f.IsDir && !f.IsSymlink && !f.IsParent && isLocal(p.source)
}

// hasParent: the active pane has a folder above it, or a nestedSource to leave.
func hasParent(m *model) bool {
	p := m.activePane()
	_, up := p.source.Parent(p.path)
	return up || p.leaves()
}

func onDirectory(m *model) bool {
	f, ok := m.activePane().cursorFile()
	return ok && f.IsDir
}

// hasTargets: there is something to act on, or a selection whose every entry is hidden,
// for checkSelection to say so.
func hasTargets(m *model) bool { return m.activePane().hasTargets() }

// opens returns the run function of an action that opens md.
func opens(md modal) func(*model) tea.Cmd {
	return func(m *model) tea.Cmd {
		m.openModal(md)
		return nil
	}
}

// The run functions of the actions.

// quit quits Twin, after asking while jobs are not done: yes cancels them, and main waits
// a bounded time for them to clean up (see jobManager.stop).
func (m *model) quit() tea.Cmd {
	if running, queued := m.jobs.counts(); running+queued > 0 {
		m.openModal(newQuitQuestion(running, queued))
		return nil
	}
	return m.quitNow()
}

// quitQuestionModal is the question quit asks while jobs run: a confirmModal of its own
// type, so that a Session's RequestQuit (session.go) does not ask it twice.
type quitQuestionModal struct{ confirmModal }

var _ uncoverer = quitQuestionModal{}

func newQuitQuestion(running, queued int) quitQuestionModal {
	return quitQuestionModal{newConfirmModal(quitQuestion(running, queued), (*model).quitNow)}
}

func (q quitQuestionModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	next, cmd := q.confirmModal.update(m, msg)
	if c, ok := next.(confirmModal); ok {
		q.confirmModal = c
		return q, cmd
	}
	return next, cmd
}

func (q quitQuestionModal) uncovered(m *model) modal {
	q.confirmModal = q.confirmModal.uncovered(m).(confirmModal)
	return q
}

// quitNow quits without asking.
func (m *model) quitNow() tea.Cmd {
	m.quitting = true
	m.stopWatching() // Its goroutine and the command waiting on it end now
	m.stopSizing()   // So do the walks counting folder sizes
	m.stopSearches() // And the finds
	return tea.Quit
}

// reread reads the active pane's directory again, and its git status; a directory that is
// gone takes the pane up to the nearest one left. Changes the watcher misses (another
// machine writing to an NFS share, a watcher that could not start) show this way.
func (m *model) reread() tea.Cmd {
	p := m.activePane()
	if s, ok := p.source.(*archiveSource); ok { // Read again only if it changed
		return rereadArchiveCmd(p.id, s)
	}
	return p.refreshCmd("")
}

// switchPane makes the other pane the active one; with the quick view or the info panel on,
// it gives the keyboard to the panel, to scroll it, and back (see panel.go).
func (m *model) switchPane() tea.Cmd {
	if m.panelOn() {
		m.panel.focused = !m.panel.focused
		return nil
	}
	m.leftPane.active = !m.leftPane.active
	m.rightPane.active = !m.rightPane.active
	return nil
}

// preview opens the viewer (F3) on the file or folder under the cursor; see viewFile.
func (m *model) preview() tea.Cmd {
	f, _ := m.activePane().cursorFile()
	return m.viewFile(f)
}

// transfer copies or moves the targets of the active pane to the other one.
func (m *model) transfer(move bool) tea.Cmd {
	p, dst := m.activePane(), m.inactivePane()
	if err := transferSources(move, p.source, dst.source); err != nil {
		return m.reportError(err)
	}
	if err := p.checkSelection(transferAction(move)); err != nil {
		return m.reportError(err)
	}
	files := p.targets()
	if err := uniqueNames(transferAction(move), files); err != nil {
		return m.reportError(err) // Possible in the trash, whose items keep their own names
	}
	note := m.leftOutNote(transferAction(move))
	p.deselect(files)
	for _, src := range []Source{p.source, dst.source} {
		if !readsLocal(src) { // Held open until the plan is in (holdsSource)
			m.planning = append(slices.Clip(m.planning), src)
		}
	}
	return tea.Batch(note, planTransferInto(p.source, files, dst.source, dst.path, dst.dirID, dst.realDir, move))
}

func (m *model) newFolder() tea.Cmd {
	p := m.activePane()
	if err := remoteWritable("MkDir", p.source); err != nil {
		return m.reportError(err)
	}
	id, src, dir := p.id, p.source, p.path
	m.openModal(newInputModal("Create folder: ", func(m *model, name string) tea.Cmd {
		if name == "" {
			return nil // Nothing typed: as good as Esc
		}
		if err := checkFolderName(name); err != nil {
			return m.reportError(err)
		}
		if !readsLocal(src) { // The connection is held until it is made (holdsSource)
			m.planning = append(slices.Clip(m.planning), src)
		}
		return createFolderCmd(id, src, dir, name)
	}))
	return nil
}

// trashAskAbove is the most items Trash moves to the trash without asking: a bigger batch
// is more likely a selection the user forgot about, and longer to put back by hand.
const trashAskAbove = 100

// trashTargets moves the targets of the active pane to the trash, as a job, at once: it is
// undone from the trash. Only a batch of more than trashAskAbove items asks first.
func (m *model) trashTargets() tea.Cmd { return m.trashThem(false) }

// trashAsking is the trash_ask action: trashTargets, but it always asks first, with an armed
// question, so a key pressed twice (vim's dd) or held asks once and answers nothing.
func (m *model) trashAsking() tea.Cmd { return m.trashThem(true) }

// trashThem is trashTargets, asking first for any batch when ask is set.
func (m *model) trashThem(ask bool) tea.Cmd {
	p := m.activePane()
	if isTrash(p.source) {
		return m.notify(alreadyInTrash(m))
	}
	if s, ok := p.source.(*sftpSource); ok {
		return m.askRemoteDelete(p, s, true) // Never a delete without asking: see sftp_write.go
	}
	if err := localFiles("Trash", p.source); err != nil {
		return m.reportError(err)
	}
	if err := p.checkSelection("Trash"); err != nil {
		return m.reportError(err)
	}
	src, dir, files := p.source, p.path, p.targets()
	job := trashJob(src, dir, files)
	if s, ok := src.(*searchSource); ok {
		job = trashFoundJob(s.spec.root, files) // Each from its own folder, as from a local pane
	}
	run := func(m *model) tea.Cmd {
		note := m.leftOutNote("Trash")
		m.activePane().deselect(files)
		return tea.Batch(note, m.startJob(job))
	}
	switch {
	case ask:
		c := newConfirmModal(trashPrompt(files), run)
		c.arm(m) // The key that asked, pressed again or held, must not answer it
		m.openModal(c)
		return nil
	case len(files) > trashAskAbove:
		m.openModal(newConfirmModal(trashPrompt(files), run))
		return nil
	}
	return run(m)
}

// trashPrompt words the trash question: the entry's name for one, else the count.
func trashPrompt(files []file) string {
	if len(files) == 1 {
		return fmt.Sprintf("Move %s to the trash?", files[0].shownName())
	}
	return fmt.Sprintf("Move %d items to the trash?", len(files))
}

// deleteTargets deletes the targets of the active pane for good, as a job, after asking.
func (m *model) deleteTargets() tea.Cmd {
	p := m.activePane()
	if isTrash(p.source) {
		return m.deleteFromTrash()
	}
	if err := remoteWritable("Delete", p.source); err != nil {
		return m.reportError(err)
	}
	if err := p.checkSelection("Delete"); err != nil {
		return m.reportError(err)
	}
	if s, ok := p.source.(*sftpSource); ok {
		return m.askRemoteDelete(p, s, false) // Asks once the server says whether it is safe
	}
	src, dir, files := p.source, p.path, p.targets()
	m.openModal(newConfirmModal(deletePrompt(files), func(m *model) tea.Cmd {
		note := m.leftOutNote("Delete")
		m.activePane().deselect(files)
		return tea.Batch(note, m.startJob(deleteJob(src, dir, files)))
	}))
	return nil
}

// deletePrompt asks whether to delete files, saying when a folder goes with everything in
// it. A symlink to a folder is only the link.
func deletePrompt(files []file) string {
	folders := 0
	for _, f := range files {
		if f.IsDir && !f.IsSymlink {
			folders++
		}
	}
	switch {
	case len(files) == 1 && folders == 1:
		return fmt.Sprintf("Delete folder %s and everything in it?", files[0].Name)
	case len(files) == 1:
		return fmt.Sprintf("Delete %s?", files[0].Name)
	case folders == 1:
		return fmt.Sprintf("Delete %d items, 1 of them a folder with everything in it?", len(files))
	case folders > 1:
		return fmt.Sprintf("Delete %d items, %d of them folders with everything in them?", len(files), folders)
	}
	return fmt.Sprintf("Delete %d items?", len(files))
}

// checkSelection refuses action while the selection is lost (see pane.selectionLost), or
// hidden: every selected entry is one the pane does not show (see hiddenSelected).
func (p *pane) checkSelection(action string) error {
	if p.selectionLost {
		return fmt.Errorf("%s: the selection changed on disk; select again", action)
	}
	if n, causes := p.hiddenSelection(); n > 0 && len(p.selectedFiles()) == 0 {
		return fmt.Errorf("%s: %s, all hidden %s; nothing to act on", action, plural(n, "selected item"), hiddenWhy(causes))
	}
	return nil
}

// leftOutNote is the notice that the active pane's selected entries it does not show are
// left out of action; nil if there are none. Taken before the action changes the selection.
func (m *model) leftOutNote(action string) tea.Cmd {
	if note := m.activePane().leftOut(action); note != "" {
		return m.notify(note)
	}
	return nil
}

// openPalette opens the command palette, with an empty query.
func (m *model) openPalette() tea.Cmd {
	m.openModal(newPaletteModal())
	return nil
}

// openFavorites opens the favorites and reads the drives again, so that one plugged in
// since the last time is there.
func (m *model) openFavorites() tea.Cmd {
	m.openModal(favoritesModal{recent: recentDirs(m)})
	return refreshDrivesCmd()
}

func (m *model) copyPath() tea.Cmd {
	p := m.activePane()
	files := p.selectedFiles()
	if n, causes := p.hiddenSelection(); n > 0 && len(files) == 0 {
		return m.reportError(fmt.Errorf("%s: %s, all hidden %s; nothing copied", "Copy Path", plural(n, "selected item"), hiddenWhy(causes)))
	}
	if len(files) == 0 { // The entry under the cursor, ".." included: it names a directory
		f, _ := p.cursorFile()
		files = []file{f}
	}
	var paths []string
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	note := fmt.Sprintf("Copied %d paths", len(paths))
	if len(paths) == 1 {
		// The end of the path names the file: a path too long for the status bar loses its start.
		prefix := "Copied "
		room := m.width - m.styles.infoToast.GetHorizontalFrameSize() - len(prefix)
		note = prefix + truncateStart(safeText(paths[0]), max(room, 1)) // Measured as drawn
	}
	return tea.Batch(copyToClipboardCmd(strings.Join(paths, "\n")), m.notify(note))
}

func (m *model) toggleSelection() tea.Cmd {
	m.activePane().toggleSelection()
	return nil
}

func (m *model) addFavorite() tea.Cmd {
	p := m.activePane()
	if err := localOnly("Add Fav", p.source); err != nil {
		return m.reportError(err) // Favorites are local directories
	}
	pathToAdd := p.path
	if f, ok := p.cursorFile(); ok && f.IsDir && !f.IsParent {
		pathToAdd = f.Path
	}
	if slices.Contains(m.favorites, pathToAdd) {
		return nil
	}
	return m.setFavorites(append(slices.Clip(m.favorites), pathToAdd))
}

func (m *model) syncPanes() tea.Cmd {
	p := m.activePane()
	return m.inactivePane().loadDirectoryCmd(p.source, p.path, "")
}

func (m *model) toggleListingMode() tea.Cmd {
	m.activePane().toggleMode()
	return nil
}

func (m *model) openInOther() tea.Cmd {
	p := m.activePane()
	f, _ := p.cursorFile()
	src := p.source
	if isSearch(src) {
		src = localFS{} // A folder found is a local one
	}
	return m.inactivePane().loadDirectoryCmd(src, f.Path, "")
}
