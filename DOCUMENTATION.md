# Twin Manager — Documentation

Twin is a two-pane file manager for the terminal in the Norton / Midnight Commander tradition: you
pick files in one pane and act on them towards the other. It is Linux-focused.

## Requirements

Install a release archive, a `.deb` or `.rpm` package (named `twin-fm`, which recommends the
optional programs below but requires none) or the Nix flake (`nix run github:meirka8/twin`); see the
README.

- Linux. Mounted drives are read from `/proc/mounts`; the favorites list unmounts with
  `udisksctl`, or `umount` for a mount that `/etc/fstab` lets users unmount.
- Optional, for the [drive picker](#drive-picker): `lsblk` (util-linux) to list the drives and
  `udisksctl` (udisks2) to mount, unmount and power them off without root.
- Optional, for 7-Zip archives: `7zz`, or `7z` / `7za` from p7zip (see [Archives](#archives)).
  Zip and tar archives need nothing.
- Optional, for [SFTP](#sftp): OpenSSH's `ssh` (or the program of `[ssh] program`), with the
  `sftp` subsystem enabled on the server.
- `xdg-open` to open files with their default application, and an editor to edit them: `$VISUAL`,
  `$EDITOR`, or `vi`.
- Optional, for previews: `pdftotext` and `pdfinfo` (poppler) for a PDF's text, and `ffprobe`
  (FFmpeg 6.0 or later) for audio and video details. Without them those files show a note.
- For Copy Path: `wl-copy` (Wayland), `xclip` or `xsel`. Without any of them Twin sends the path
  to the terminal with the OSC 52 escape sequence, which most current terminals put on the
  clipboard.

## Running

```bash
go run ./cmd/twin-fm
```

or build the `twin-fm` binary first:

```bash
go build ./cmd/twin-fm
./twin-fm
```

The left pane, active, starts in the current directory. The right pane reopens in the directory
it was in when Twin last quit, or in the current directory if that one is gone (see
[State](#state)).

`twin-gui` is the same program in a window of its own: see [The window](#the-window-twin-gui).

`twin-fm --help` lists the options; `twin-fm --version` prints the version. Any other argument is an
error. The release archives, the packages and the Nix flake install a man page, `man twin-fm`, which
lists the options, the actions with their keys and the environment variables.

A folder of 100,000 entries is read and drawn in about 70 ms on a warm cache (a desktop, a
tmpfs); the entries are read in parallel above 2,000 and only the rows on screen are styled.

### Changing the shell's directory on exit

A program cannot change the directory of the shell that started it, so Twin comes with a small
shell function, `tw`, that runs Twin and then changes to the directory the active pane was in
when Twin ended. In the trash or in search results, that is the folder the pane came from. Add
one line to your shell's startup file:

```bash
eval "$(twin-fm --shell-init bash)"     # ~/.bashrc
eval "$(twin-fm --shell-init zsh)"      # ~/.zshrc
twin-fm --shell-init fish | source      # ~/.config/fish/config.fish
```

Then start Twin as `tw` (arguments are passed on). `tw` makes a temporary file with `mktemp`,
runs `twin-fm --cwd-file FILE`, reads the folder from the file as data (never as a command, so
any folder name works, even one with a newline at the end), changes to it if it is an absolute
path to a folder, removes the file and returns Twin's exit status. The function is the same
fixed text every time; `twin-fm --shell-init bash` prints it for you to read first. Your own
aliases and functions (of `cat`, `rm`, `printf`, `test`, zsh global aliases) do not change what
it runs, and in fish it calls your `cd`, so a wrapper such as zoxide's keeps working. If the
shell itself is killed while Twin runs, the empty temporary file stays in `$TMPDIR`.

`--cwd-file PATH` (or the environment variable `TWIN_CWD_FILE`, which must be an absolute path) is the part Twin does: when it
ends, whether by Quit, by its terminal closing or by `kill`, it writes the folder into `PATH`,
with no newline. The file must be new or empty: Twin creates it with mode 0600 if it is
missing, and otherwise writes only into an empty regular file of your own with no other hard
link, never through a symbolic link and without opening a FIFO or a device at all. Anything
else it leaves alone, saying why on the terminal. If the write fails, the file is emptied again, so the shell stays where it was. Twin removes `TWIN_CWD_FILE` from what it
passes on, so a program started from Twin does not write the file.

## The screen

- **Panes.** Each pane shows its directory path in its top border (see
  [Pane header and footer](#pane-header-and-footer)) and its entries below, on every line of the
  box: directories first, then files, each group sorted by name in byte order (capitals before
  lowercase). Hidden files are always shown. Every directory except `/` starts with a `..` entry
  that leads to the parent; its row reads "parent directory" and the status bar shows its
  permissions. Symbolic links end in `@`; a link to a directory is listed with the directories
  and is entered like one. A link that is broken, or loops, is drawn in the `symlink.broken`
  colour (struck through in the mono theme).
- **Full mode.** The default. Each row shows the name, then the size, the age and the
  permissions. The size is in K, M or G with 1024 units, fitted to 4 cells. A folder shows `-`
  until it is counted (see [Folder sizes](#folder-sizes)), `…` while it waits its turn, the count
  so far, dimmed, while it is counted, `?` if it cannot be opened, and then its size. A mark in
  front of a size says it is not exact: `≥` when something was not counted (unreadable entries,
  a folder on another mount or device, or one already on the way down), `≤` when there were more
  than 262,144 hard-linked files, so some may count twice, and `~` for both. A marked size
  takes three cells; in ASCII terminals the marks are `>`, `<` and `..`. The age is relative (`now`, `5m`, `3h`, `2d`, `3w`, `3mo`, `1y`) and its colour
  follows the freshness. The permissions are written as in `ls -l`. The columns drop from the
  right as the pane narrows: permissions first, then age, then size. A column of git marks comes
  before the size (see [Git column](#git-column)) and drops last.
- **Icons.** A name may have an icon in front of it, by what the entry is: a directory, a link,
  an executable, or a file by its name or extension. An icon takes 2 cells (the glyph and a
  space). When the pane narrows, the columns drop to leave room for the name and never for the
  icon. See `[view] icons` in the [configuration](#configuration).
- **Brief mode.** Names only, in 1 to 3 columns of at least 16 cells, filled down and then
  across. Alt+T switches the active pane between Full and Brief (`listing_mode`). A terminal
  without the keyboard protocol sends Alt+T as Esc then `t`; GNOME Terminal with its menu bar
  shown may keep the key for itself, so bind another with `listing_mode` under `[keys]`. Unlike
  Midnight Commander's Alt+T, which has more layouts, there are two modes.
- **Long names.** A name too long for its cell is cut in the middle, keeping an extension of up
  to 8 cells: `very-long…name.go`.
- **Unsafe characters.** Control characters, invalid UTF-8, bidirectional controls and line
  separators in names, paths, messages and previews are drawn as `?`, and a tab in a name as
  `→`, so a file name cannot move the cursor or change the terminal. The files keep their real
  names for every operation.
- **Active pane.** The active pane has a blue border, the other a grey one. Copy and move always
  go from the active pane into the other pane's directory.
- **Status bar.** Shows the entry under the cursor as
  `name | permissions | owner | size | yyyy-mm-dd hh:mm:ss | → link target`, the quick-search
  query, the questions Twin asks (overwrite? delete? unmount? move to the trash?) and, in
  red, the latest error.
- **Status line.** The size is left out for a folder and for a link, and the link target only
  shows for a link. A long name is cut in the middle. The owner is the user's name, or the uid
  when the user has no name. The `..` entry reads `.. | parent directory | …`, with its
  permissions, owner and time after it.
- **Status bar notices.** A notice, such as `Copied <path>` after Copy Path, replaces the status
  line for a moment, in the information colour. It is not written to the error log, and an error
  toast hides it.
- **Key bar.** One line at the bottom, as in Midnight Commander: each bound function key, F1 to
  F12, with the title of its action. An action that cannot run now (View on a directory, Copy
  with nothing under the cursor) is dimmed. The keys share the width; on a terminal too narrow
  for all of them, the bar keeps the first actions (Quit, Help, Palette) and drops the rest. A
  key you unbind in the [config file](#configuration) leaves the bar.

## Pane header and footer

The pane's top and bottom border carry a header and a footer, so the entries get the whole box.

```
┌─ ~/src/twin  main ↑1 ↓2 ●3 ────────── 41G free ─┐
│ ...                                             │
└─ 2 selected · 25K ─────────────────── 9 items ─┘
```

**Header.** From the left: the directory's path, with the home directory written as `~` on a
local pane; the git branch (or the short commit when HEAD is detached) with `↑ahead ↓behind`
of its upstream and `●changed`, the number of paths in the repository that are changed, untracked or conflicted; and, at the
right, `NNG free`, the space an unprivileged user can still write on the directory's filesystem
(the unit follows the size: K, M, G or T). When the pane is not sorted by name from A to Z, the
sort shows at the right, before the free space: an arrow and the key, `↑name`, `↓time` (`+`
and `-` in ASCII mode); see [Sorting](#sorting). It stays when the free space goes. The active pane's path is bold in the accent colour,
the inactive one's in the subtle colour.

As the pane narrows, the header gives way in this order:

1. The folders of the path shrink to their first letter (`~/s/twin`); a hidden folder keeps its
   dot (`.c` for `.config`).
2. The free space goes.
3. The path loses its start, marked with `…`, down to 12 cells, so the branch stays.
4. The ahead/behind counts and the changed count go.
5. The branch goes.
6. The path is cut further; below about 6 cells it fills the border.

**Footer.** `N selected · size` when entries are selected. The size counts the files, and a
selected folder once it is counted ([Folder sizes](#folder-sizes)). It reads `≥ size` while a
selected folder is not counted, is waiting, is being counted, failed, or was not counted whole.
A selected symlink to a folder counts as the link itself, and a file hard-linked into two
selected folders counts twice. `N items` is at the right (the `..` entry is not counted). While the
[filter](#filter) or the hidden-files toggle hides entries it reads `N of M items`, and
`+N hidden` follows the selection when selected entries are hidden. On a narrow pane the item
count goes first, then the size.

**Git.** Git runs only on local directories, and only when `[view] git` is not `false`. It runs
nothing the repository configures: a repository's own filters, fsmonitor and transports are
turned off for the run, so entering a cloned archive cannot start its programs. Git, and the
programs your own git configuration starts (a git-lfs filter, say), get only the absolute
entries of your `PATH`, so a `.` or other relative entry never finds a program in the
repository. The status is
read once per repository and kept, and read again when a pane reloads or enters the
repository. During a burst of changes (see [Refreshing](#refreshing-the-panes)) it is read at
most every 5 seconds, and always once the burst settles. If git is missing, or fails in a repository, the header just has no branch; a
failure is written to the [error log](#errors) once per repository, not at every reload. Twin
never writes to the repository (`git status` runs with `--no-optional-locks`).

### Git column

In Full mode, inside a repository, a column before the size shows one mark per entry:

| Mark | Meaning |
| --- | --- |
| `?` | Untracked |
| `●` | Staged |
| `M` | Modified in the work tree |
| `U` | Conflicted |
| blank | Clean, or ignored |

A folder shows the strongest mark of anything below it, with conflicted the strongest, then
modified, staged and untracked. The column only appears inside a repository, and it is the last
to drop when the pane narrows. `[view] columns` can leave it out.

### Folder branches

With `[view] folder_branches = true` (off by default), a subfolder that is the top of a git
repository or a linked worktree shows its checked-out branch after its name: the branch glyph and
the name with Nerd Font icons, ` [name]` without. A detached HEAD shows its first 7 hex digits,
which is what a submodule usually has; a bare repository shows nothing. There is no key or palette
action for it, and a change of the setting applies as soon as the file is saved.

The branch only takes the cells the full name leaves free in its column, in Full and Brief mode.
It is cut in the middle to fit and left out unless at least 2 cells of the name show, so it never
cuts the name or pushes a column. Selecting and sorting are not affected.

Twin reads the file `HEAD` of the repository directly and starts no git process; it never reads
the repository's configuration. It does so only for local directories, only for folders on local
filesystem types (not FUSE, NFS, CIFS or autofs), and a `.git` file that leads onto one of those
gives nothing. At most 300 folders are looked at, within about 250 ms, for each listing; the rest
show no branch. The text of a branch name is shown with control characters made inert.

The watcher does not see a branch switched inside a subfolder. Ctrl+R (`reread`) or entering the
folder again shows the new one.

## Keys

### Shortcuts

Press F1 for the help screen with every key, or Ctrl+P (F9) for the command palette, which
finds an action by name. Most shortcuts are Alt+letter; the classic ones also answer to the
Midnight Commander function key. In a terminal with the Kitty keyboard protocol (Kitty, Ghostty and foot, for example) the
Alt and Ctrl shortcuts also work while the keyboard is in another layout, such as Hebrew or
Russian; in other terminals they need a Latin layout.

These are the default keys, the `twin` preset. The columns mc, tc and vim are the keys of the
[key presets](#key-presets) of those names where they differ (none: the action is left to the
palette). The [config file](#configuration) can change them, naming each action as in the last
column.

<!-- shortcuts: generated from actions.go by `go test ./internal/twin -run TestDocumentationShortcutTable -update` -->
| Key | F-key | mc | tc | vim | Action | Name |
| --- | --- | --- | --- | --- | --- | --- |
| `Alt+Q` `Ctrl+C` | `F10` | | | `Alt+Q` `F10` `Ctrl+C` `q` | Quit; asks first while jobs run | `quit` |
| | `F1` | | | | Show every key | `help` |
| `Ctrl+P` | `F9` | | `F9` | | Command palette: find any action by name and run it | `palette` |
| `Tab` | | | | | Switch the active pane; with Quick View or Info on, move the keyboard to it, to scroll it, and back | `switch_pane` |
| `Alt+V` | `F3` | | | | View the file or folder under the cursor | `preview` |
| `Alt+E` | `F4` | | | | Edit the file under the cursor with $VISUAL, else $EDITOR, else vi; both panes are read again after | `edit` |
| | | | | | Edit the file under the cursor in a new tmux or zellij pane; Twin keeps running and rereads the panes as files change | `edit_split` |
| `Alt+C` | `F5` | | | | Copy to the other pane | `copy` |
| `Alt+M` | `F6` | | | | Move to the other pane | `move` |
| `Shift+F6` `Alt+R` | | | | `Shift+F6` `Alt+R` `r` | Rename the entry under the cursor in place; with two or more selected, Multi-Rename | `rename` |
| `Ctrl+M` | | | | | Rename many entries by a pattern ([N] name, [E] extension, [C] counter, find and replace, case), with a table of the new names first; Ctrl+M needs the Kitty keyboard protocol, elsewhere use Rename on two or more selected | `multi_rename` |
| `Alt+F7` `Alt+/` | | | | | Find files by name and content below the active pane's folder; the results are a panel to view, edit, copy out or trash from, and Enter goes to a file | `find` |
| `Alt+N` | `F7` | | | | Create a folder in the active pane | `mkdir` |
| `Shift+F4` | | | | | Create an empty file in the active pane, never over an existing one, and edit it | `new_file` |
| | | | | | Change the permissions of the selection or the entry under the cursor, optionally of everything inside, folders and files apart (not undone) | `chmod` |
| | | | | | Change the owner and group of the selection or the entry under the cursor, optionally of everything inside (not undone) | `chown` |
| | | | | | Make a symlink in the other pane's folder to the entry under the cursor, or to each selected one; never over an existing name | `symlink` |
| | | | | | Make a symlink holding the relative path, in the other pane's folder, to the entry under the cursor or each selected one | `symlink_relative` |
| | | | | | Make a hard link in the other pane's folder to the file under the cursor or each selected one; same filesystem only, never a folder | `hardlink` |
| `Alt+F5` | | | | | Pack the selection or the entry under the cursor into a new archive (zip, tar.gz, tar.zst or tar) in the other pane's folder; never over an existing name | `pack` |
| `Delete` | `F8` | | | | Move to the trash; asks first for more than 100 items | `trash` |
| `Alt+D` | | | | `d` | Move to the trash after asking, always: Alt+D, which Esc then d arrives as; vim's d, so that dd asks once (the second d answers nothing) | `trash_ask` |
| `Shift+F8` `Shift+Delete` | | | | | Delete permanently, after asking | `delete_permanently` |
| `Ctrl+Z` | | | | | Undo the last move, rename, trash, new folder or links made, after asking | `undo` |
| `Alt+Z` | | | | | In the trash: put the items back where they were | `restore` |
| | | | | | Delete everything in the trash for good, after asking | `empty_trash` |
| `Alt+P` | | | | | Copy the full path to the clipboard | `copy_path` |
| `Insert` | | `Insert` `Ctrl+T` | `Insert` `Space` | `Insert` `v` | Select or deselect the entry under the cursor, then move down | `select` |
| `Space` | | `Space` `Ctrl+Space` | none | | Count the size of the folder under the cursor, or count it again | `folder_size` |
| | | | | | Count the size of every folder shown: files once however many hard links they have, symlinks not followed, other filesystems not entered | `size_all` |
| `+` | | | | | Select the files shown that match a pattern like *.go (folders: end it with /) | `select_group` |
| `-` | | | | | Deselect the files shown that match a pattern like *.go (folders: end it with /) | `unselect_group` |
| `*` | | | | | Invert the selection of the files shown; folders keep theirs | `invert_selection` |
| | | | | | Select the files shown with the extension of the file under the cursor | `select_extension` |
| | | | | | Select the entries shown whose names the other pane has too | `select_same` |
| `Shift+F2` | | | | | Compare the panes: replace both selections with what the other side lacks, the newer of two files and files that differ in size (times within 2 s count as equal); folders are not entered | `compare` |
| `Alt+S` | | | `Alt+S` `Ctrl+F` | | Show a remote folder over SFTP in the active pane: type [user@]host[:port][/path] or pick a recent target or a host of ~/.ssh/config; ssh does the login (your config, agent and keys), and Ctrl+T logs in in the terminal when it needs to ask. Files there can be viewed, copied both ways, renamed and deleted for good; Esc at / comes back | `sftp_connect` |
| | | | | | Compare the panes' folders as whole trees (name, size, time; contents on request) and show a plan of what to copy which way, to edit and run; deleting is opt-in and goes to the trash | `sync_dirs` |
| | `F2` | | | | User menu: run a shell command of the config's [[menu]] entries on the file under the cursor, the selection or the panes' directories; both panes are read again after | `user_menu` |
| `Ctrl+O` | | | | | Run your shell ([shell] program, else $SHELL) in the active pane's folder; exit it to come back, and both panes are read again | `shell` |
| | | | | | Run your shell in a new tmux or zellij pane, in the active pane's folder; Twin keeps running and rereads the panes as files change | `shell_split` |
| `:` `Alt+X` | | | | | Command line: type a line for your shell and run it in the active pane's folder (a plain cd moves the pane); Ctrl+Up and Ctrl+Down go through the history, Esc keeps the line for later. ":" opens it while the quick search is empty | `command_line` |
| `Alt+Enter` | | | `Alt+Enter` `Ctrl+Enter` | | Type the names of the selected entries, or of the entry under the cursor, at the command line's cursor, quoted for your shell (full paths on the trash and search results); opens the command line | `insert_names` |
| `Ctrl+X` | | | | | On the command line, a menu of what to type at its cursor: p the active pane's folder, P (or Ctrl+P) the other pane's, t the names of the selection, T their full paths, n the name under the cursor; opens the command line | `insert_menu` |
| | | | `Ctrl+Shift+Enter` | | Type the full paths of the selected entries, or of the entry under the cursor, at the command line's cursor, quoted for your shell | `insert_paths` |
| | | | `Ctrl+P` | | Type the active pane's folder at the command line's cursor, quoted for your shell | `insert_dir` |
| | | | | | Type the other pane's folder at the command line's cursor, quoted for your shell | `insert_other_dir` |
| | | `Alt+H` | | | The command line's history, newest first: Enter puts a line on the command line to edit or run | `command_history` |
| `Alt+F` `Ctrl+\` | | | `Alt+F` `Ctrl+\` `Ctrl+D` | | Favorites, drives and the directories visited most | `favorites` |
| `Alt+F1` | | | | | Drive picker for the left pane: go to a drive, mount, unmount or power it off, or pick an ssh host (Alt+F1 may be taken by the desktop: use the palette) | `drives_left` |
| `Alt+F2` | | | | | Drive picker for the right pane, as Left Drives (Alt+F2 may be taken by the desktop: use the palette) | `drives_right` |
| `Alt+A` | | | | | Add a directory to the favorites | `add_favorite` |
| `Alt+I` | | | | | Sync panes: open the active pane's directory in the other pane | `sync_panes` |
| | | `Ctrl+U` | `Ctrl+U` | | Swap the two panes, each side's tabs with them; the keyboard stays with the pane it was on | `swap_panes` |
| `Alt+O` | | | | `Alt+O` `o` | Open the directory under the cursor in the other pane | `open_in_other` |
| `Alt+Left` `Alt+Y` | | | | | Go back to the directory the active pane was in before | `back` |
| `Alt+Right` `Alt+U` | | | | | Go forward again, after Back | `forward` |
| | | | `Ctrl+PgUp` | `h` | Go to the parent folder, as Enter on ".." does; at the top of the trash, search results, an archive or an SFTP pane, leave it | `parent` |
| `Alt+H` | | none | `Alt+H` `Alt+Down` | | The active pane's directory history, newest first: go to any of them | `history` |
| `Ctrl+T` | | none | | | Open a new tab in the active pane, on its directory | `new_tab` |
| `Ctrl+W` | | | | | Close the active pane's tab and show the next one; the last tab stays | `close_tab` |
| `Ctrl+Tab` `Alt+PgDn` | | | | | Show the active pane's next tab (Ctrl+Tab needs the Kitty keyboard protocol; elsewhere it is Tab) | `next_tab` |
| `Ctrl+Shift+Tab` `Alt+PgUp` | | | | | Show the active pane's previous tab (Ctrl+Shift+Tab needs the Kitty keyboard protocol) | `previous_tab` |
| `Ctrl+Q` | | | | | Show in place of the other pane the start of the file under the cursor, or what a folder holds, as the cursor moves; again to show the pane | `quick_view` |
| `Ctrl+L` | | | | | Show in place of the other pane the details of the entry under the cursor: size, mode, owner, times, filesystem, type; again to show the pane | `info` |
| `Alt+J` | | | | | Jobs panel: progress; pause, resume or cancel a job, read its errors | `jobs` |
| `Alt+L` | | | | | Error log | `error_log` |
| `Alt+T` | | | | | Switch the active pane between Full mode (size, age, permissions) and Brief mode (names in columns) | `listing_mode` |
| `Ctrl+R` | | | | | Read the active pane's directory and its git status again | `reread` |
| `Ctrl+F3` | | | | | Sort the active pane by name; again to reverse | `sort_name` |
| `Ctrl+F4` | | | | | Sort the active pane by extension; again to reverse | `sort_ext` |
| `Ctrl+F5` | | | | | Sort the active pane by modification time, newest first; again to reverse | `sort_time` |
| `Ctrl+F6` | | | | | Sort the active pane by size, biggest first; again to reverse | `sort_size` |
| `Alt+.` | | | | | Show or hide the hidden files (dotfiles) in the active pane | `toggle_hidden` |
| `Ctrl+F` | | | `Ctrl+S` | | Filter the active pane: show only the names that contain the text, or match a pattern like *.go; Esc clears it | `filter` |
| | | | | `/` | Start the quick search: the keys typed next go to it, even those an action has, until Esc, Backspace on an empty search or a move | `quick_search` |
| | | | | `j` | Move the cursor down an entry, as Down does | `cursor_down` |
| | | | | `k` | Move the cursor up an entry, as Up does | `cursor_up` |
| | | | | `g` | Move the cursor to the first entry, as Home does | `cursor_top` |
| | | | | `G` | Move the cursor to the last entry, as End does | `cursor_bottom` |
| | | | | `Ctrl+D` | Move the cursor down half the entries the pane shows | `half_page_down` |
| | | | | `Ctrl+U` | Move the cursor up half the entries the pane shows | `half_page_up` |
| | | | | `l` | Open the entry under the cursor, as Enter does: a folder is entered, a file opened | `open` |
<!-- end of shortcuts -->

### Key presets

`[keymap] preset` in the [config file](#configuration) chooses the keys Twin starts from:

```toml
[keymap]
preset = "tc"                    # "twin" (the default), "mc", "tc" or "vim"
type_to_search = true            # Typing starts the quick search (the vim preset: false)
```

- `twin` is the keys of the [shortcut table](#shortcuts).
- `mc` is for Midnight Commander hands: Ctrl+T selects (Insert too), Ctrl+U swaps the panes,
  Ctrl+Space counts a folder's size (Space too), Alt+H is the command line's history. New Tab
  and the directory history lose Ctrl+T and Alt+H and stay in the palette.
- `tc` is for Total Commander hands: Space selects (Folder Size is left to the palette),
  Ctrl+D the favorites, Ctrl+S the filter, Ctrl+F the SFTP connect dialog, Ctrl+U swaps the
  panes, Alt+Down the directory history, Ctrl+P types the active pane's folder on the command
  line (the palette keeps F9), Ctrl+Enter types the names there (as Alt+Enter still does) and
  Ctrl+Shift+Enter their paths, Ctrl+PgUp goes up a folder. Total Commander's Alt+Enter
  (properties) is not taken from Insert Names: Info stays on Ctrl+L.
- `vim` moves with letters: `j` and `k` down and up, `h` up a folder (Parent), `l` opens the
  entry (as Enter), `g` and `G` the first and the last entry, Ctrl+D and Ctrl+U half a page
  down and up (Ctrl+U is not Swap Panes here), `/` the quick search. The other letters go only
  to actions that ask first or can be undone: `d` is Trash (Ask) (`trash_ask`), which always
  asks before moving to the trash (undone by Ctrl+Z), and holds the question back for a
  moment, so a reflexive `dd` asks once and its second `d` answers nothing (y answers, once
  the keys have been still for half a second); F8 and Delete still trash without asking.
  Alt+D is no key here: a terminal sends Alt+D as Esc and then d, so an Esc pressed just
  before `d` and read with it (a quick hand, tmux, ssh) arrives as Alt+D. `r` renames, `v` selects, `o` opens the folder in the other pane, and `q` quits at
  once, as in ranger and lf, asking only while jobs run (Alt+Q, F10 and Ctrl+C still quit). Every other action keeps its
  default keys, and `:` is the command line as in every preset. It also sets
  `type_to_search = false`: a letter no action has does nothing, so `/` is how a search starts.
  Inside the search every key that types types, `j`, `d`, Space and Delete too, until Esc,
  Backspace on the empty search, Enter or a move.

A preset changes only the keys it names; every other key stays as in the twin column. The
`[keys]` section then applies on top, and its keys win: an action `[keys]` names gets exactly
the keys it lists, whatever the preset gave it, and loses the preset's. A change of the preset
applies as soon as the file is saved. A preset Twin does not know is an error that names the
ones it does, and changes nothing.

`type_to_search` says whether typing a character that no action has starts the
[quick search](#quick-search). It is `true` in every preset but vim, and setting it applies to
any preset: `false` in twin makes a pane ignore typed text (and pastes) until Quick Search
opens the search, `true` in vim brings type-to-search back for the letters vim leaves free.

What the presets leave out:

- Midnight Commander's chords (Ctrl+X then a key: Ctrl+X C chmod, Ctrl+X O chown, Ctrl+X S
  symlink): Twin has no chords, and Ctrl+X is Insert Menu. The actions are in the palette
  (`chmod`, `chown`, `symlink`); `[keys]` can give each a key of its own.
- The F9 menu bar of both: F9 is the command palette, which lists every action.
- Total Commander's Ctrl+Enter and Ctrl+Shift+Enter reach Twin only in a terminal with the Kitty
  keyboard protocol; elsewhere they arrive as Enter. Alt+Enter types the names too, Insert Menu
  (Ctrl+X, then n, t or T) the names or paths, and the palette has Insert Paths.
- Keys that move around a pane (arrows, PgUp/PgDn, Home/End, Enter, Esc, Backspace) are the
  pane's in every preset: a preset never takes them.
- mc's Ctrl+Space is Ctrl+Space only where the terminal sends it as such (most do); Space
  counts a folder anyway.
- vim's chords and counts: `dd`, `yy`, `gg`, `3j`, `5G` and the like. A key is one action, so
  `d` alone trashes, `g` alone goes to the top, and digits do nothing. Neither are marks (`m`,
  `'`), registers, visual mode (`v` selects one entry and moves down; Shift+Up/Down select a
  range), `n`/`N` for the next match or `:` commands (`:` is Twin's command line for the shell).

These actions have no key in the twin preset and are in the palette: Swap Panes (`swap_panes`:
the two sides trade their panes, each with its tabs; the keyboard stays with the pane it was
on), Parent (`parent`: up a folder, as Enter on `..`, or out of the trash, search results, an
archive or an SFTP pane at its top), Quick Search (`quick_search`, see
[Quick search](#quick-search)) and the moves the vim preset gives letters: Cursor Down and Up
(`cursor_down`, `cursor_up`), First and Last Entry (`cursor_top`, `cursor_bottom`), Half Page
Down and Up (`half_page_down`, `half_page_up`) and Open (`open`, as Enter). The arrows, PgUp/PgDn,
Home/End and Enter do the same and stay the pane's. Trash (Ask) (`trash_ask`, vim's `d`) is
Trash that always asks first.

### Command palette

Ctrl+P or F9 opens the command palette in place of the active pane. It lists every action with
its keys. Typing narrows the list by a fuzzy match against each action's title, name and help
line, best match first (titles before names before help lines); the query can be in any script,
and can be pasted. Up, Down, PgUp and PgDn move the cursor, and the help line of the action
under it is shown at the bottom. Enter runs the action as its key would, and whatever it opens
(a prompt, the favorites) takes the palette's place. An action that cannot run now is dimmed,
and Enter on it says what it needs, such as "Copy needs selected files, or a file or folder
under the cursor." Esc closes the palette, and so does the key that opened it. The palette does
not list itself. It replaces Midnight Commander's F9 menu, and reaches actions that have no key.

### Help

F1 opens the help screen in place of the active pane: the keys that move around a pane and type
the quick search, then every action with all its keys under a heading (Files, Panes, Favorites
and drives, Twin). It is generated from the actions and the pane's keys, so it shows the keys
the [config file](#configuration) gave them. Up/Down (or k/j), PgUp/PgDn (or Space), Home/End
(or g/G) scroll it. Esc, q and F1 close it. Some terminals keep F1 for themselves (GNOME
Terminal opens its own help); the command palette lists Help too.

### Moving around

| Key | Action |
| --- | --- |
| `↑` `↓` | Move the cursor |
| `←` `→` | In Brief mode, move a column left or right |
| `PgUp` `PgDn` | Move the cursor by the entries a pane shows: a page (all visible columns in Brief mode) |
| `Home` `End` | First or last entry |
| `Enter` | Enter a directory, or open a file with the first matching [`[[open]]` rule](#opening-and-editing-files), else `xdg-open`. On `..`, go up with the cursor on the directory you came from |
| `Shift+↑` `Shift+↓` | Select a range: each press selects the entry under the cursor and moves on. If that entry is already selected, the range deselects instead. `..` is skipped; any other key ends the range |
| any letter, digit or symbol, in any script | Quick search. `+` `-` `*` (the keypad ones too) are commands while the quick search is empty: see [Selecting](#selecting); so is `:`, the [command line](#command-line) |
| `Esc` | Clear the quick search |

### Quick search

Typing in a pane jumps to a match; there is nothing to open first. Each character extends the
query, which is shown in the status bar; letters of any script count, and a paste adds to the
query as if typed. The cursor jumps to the first entry whose name starts with the query,
ignoring case; if there is none, to the first entry that contains the query's characters in
order (`cmg` finds `commands.go`). Backspace deletes the last character of the query. Esc,
↑/↓, PgUp/PgDn and Enter clear the query.

A key that types and also has an action (`+`, `-`, `*`, or one the config gave an action) runs
the action only while the quick search is empty. With text in the search it types, so a search
cannot start with such a character, though a paste can. The search ends when any action runs,
and when the entry it found leaves the listing or the filter hides it. With `[keymap]
type_to_search = false` (the vim preset's default) typing and pastes start no search at all:
Quick Search (`/` in vim) does. See [Key presets](#key-presets).

The action Quick Search (`quick_search`, in the palette; bind it a key in `[keys]`) opens the
search empty, shown as `Search:` in the status bar: from then on every key that types goes to
it, `+`, `:` and the other keys of actions too. Esc, or Backspace while it is empty, closes it.

### Selecting

Insert selects or deselects the entry under the cursor and moves down. Space does not select:
it counts the size of a folder (see [Folder sizes](#folder-sizes)). Space acts only while the quick search is
empty; with text in it, Space types. These select many at once:

- `+` (Select Group) and `-` (Unselect Group) ask for a pattern, starting with `*`. The pattern
  is the [filter's](#filter): a glob such as `*.go`, or a part of the name, in any case. It
  takes files only; end it with `/` to take folders only. An empty pattern cancels.
- `*` (Invert Selection) inverts the selection of the files. Folders keep their state.
- Shift+Up and Shift+Down select a range as the cursor moves. The first press decides: on an
  entry that is already selected, the range deselects. `..` is skipped, and any other key ends
  the range. A terminal that does not report Shift with the arrows (the Linux console) can use
  Insert.
- Select by Extension (palette only) selects the files shown with the extension of the file
  under the cursor, in any case. On a file without an extension it selects the files without
  one; a name that only starts with a dot counts as having none.
- Select Same as Other Pane (palette only) selects the entries whose name and kind (file or
  folder) the other pane lists anywhere in its listing.

These act only on the entries the pane shows. An entry that the filter or the hidden-files
toggle hides is never selected or deselected by them, and stays selected if it was (see
[Selection and hidden entries](#selection-and-hidden-entries)). `..` is never selected.

### Compare directories

Shift+F2 (Compare Directories) replaces the selection of both panes with the entries that
differ: what the other side lacks, the newer file of each pair, and files of different size.
F5 then copies across what is missing or newer.

- Times up to 2 s apart count as equal, for FAT drives. Files of different size are selected on
  both sides as different, even within 2 s.
- A file against a folder, or a name listed twice (in the trash), is different on both sides.
- Folders are compared by name only, without looking inside. Names match exactly, also on a
  case-insensitive drive. Contents are not compared; [Synchronize directories](#synchronize-directories) can.
- Entries that the filter or the hidden-files toggle hides are never selected; the notice counts
  them.
- It works on local folders and on the trash.

The notice reads like `Left: 3 newer, 2 only here · Right: 1 only here`, or `No differences
(folders compared by name only)`. When every newer file shown is exactly 1 hour newer with the
same size, it adds `all newer by exactly 1 hour: a FAT drive across a DST change?`.

It refuses, and leaves the selections as they were, while a pane is still being read, when a
directory could not be read in full (press Ctrl+R, then compare again) and when both panes show
the same directory.

### Synchronize directories

Synchronize Directories (palette only, `sync_dirs`) compares the folders of the two panes as whole
trees and shows a plan of what to copy which way. You edit the plan and run it. It works on two
local folders; the trash and other sources are refused. It also refuses when both panes show the
same folder, when one folder is inside the other (by path or by identity, so a bind mount or a
link does not get round it), while a pane is still being read and when a listing is incomplete
(Ctrl+R, then try again).

The scan is a job (Alt+J shows it, and it can be cancelled). It only reads: it never follows a
symlink, never enters a folder on another mount, and keeps its open descriptors bounded however
deep the tree is.

- Entries are paired by name, byte for byte. On a drive that ignores case, names that differ only
  by case are blocked, so a file is never paired with, overwritten by or trashed in place of
  another that merely looks alike.
- Times within 2 s count as equal (not a setting). A file is different when its size differs.
- Symlinks are compared by their target and copied as links, whatever `[copy] symlinks` says. A
  link against a file is always different.
- A folder on both sides is entered. A folder on one side only is one item, the whole of it.
- The default plan copies the newer file over the older one and copies an entry that is on one
  side only across. Different entries and blocked ones are skipped.
- Copying over a file that is not older (the newer one, or one of the same time), or over another
  kind of entry, happens only when you choose the direction yourself. Such an item is marked `→!`
  or `←!` and counted in the totals and in the y/n question.
- Contents are not compared unless you ask (`c`), so files of equal size and time are shown as
  same without a read; the plan line says how many were not compared.
- Blocked entries are never synced: a mount point, a FIFO, socket or device, a folder against a
  file, a folder that could not be read, a case alias, a folder that holds the other tree's top.

Marks between the two sides: `→` copy to the right, `←` copy to the left, `=` same, `≠` different
(skipped), `·` skipped, `✗` trash, `!` blocked; `!` after an arrow means it overwrites a file that
is not older. On `TERM=linux` and `dumb` they are `>`, `<`, `=`, `#`, `.`, `x` and `!`.

| Key | Does |
| --- | --- |
| `Up` / `Down`, `PgUp` / `PgDn`, `Home` / `End` | Move through the entries |
| `Right` / `Left` | Copy to the right / to the left |
| `s` | Skip |
| `d` | Trash an entry that is on one side only |
| `Space` | Back to the default for the entry |
| `1`, `2`, `3` | Show or hide the same, the different and the one-sided entries (the same ones are hidden at first) |
| `c` | Compare contents byte for byte; scans again and drops your choices |
| `Enter`, then `y` | Run the plan |
| `Esc` | Close |

Only the entries shown run: hide a group and its entries are left alone. Sending to the trash is
opt-in for each one-sided entry and is always a move to the trash, never a permanent delete. What
the trash cannot take (a filesystem without a usable trash) is kept and reported. Ctrl+Z puts back
what was trashed. A one-sided folder the scan could not read in full (a subfolder it may not
list, such as one that is execute-only) is never trashed, since it may hold what the scan
could not see; it can still be copied.

The run is one job, with copies first and trashes last. Anything changed since the scan is
refused, not copied or overwritten: identity, change time, size and modification time of each
source and each file to overwrite are checked again, and a one-sided folder also its counts and its
newest time. A folder of either tree swapped for a link or another folder is refused too. Scan
again (run Synchronize Directories again) after such a refusal. A run that fails or is cancelled
leaves every item as it was or synced whole; what was done stays done and nothing is rolled back.
Copies are not undoable, trashes are.

Compare Directories (above) only selects what differs; the content compare and the action plan
are here.

### Folder sizes

Space on a folder counts what is in it, again if it was counted before; it leaves the cursor
and the selection as they are. Size All Folders (palette only) counts every folder the pane
shows. Only local folders are counted; Space on a file, a symlink to a folder or `..` does
nothing. The footer adds the size of a selected folder once it is counted.

A pane counts one folder at a time and queues the rest. Space on a folder that is waiting, or
stuck (a hung network or FUSE mount), starts it again first; a stuck call keeps its open folders
until it returns. The count stops when the pane goes to another directory or Twin quits. A
reload keeps the size of a folder that has the same identity and modification time; a changed
folder shows `-` again.

The size is the apparent size, as `du --apparent-size -x` counts it: the size of every file that
is not a folder, a file with several hard links once, a symlink as itself and never its target.
The count never enters a folder on another mount or device (a drive, a bind mount, a btrfs
subvolume), and never follows a symlink. What it could not read, or skipped for that reason, is
reported in the [error log](#errors) and marks the size as described under
[Full mode](#the-screen). In the trash, Size All Folders says it works on the local filesystem
only.

### Tabs

Each side of the screen has its own tabs, as in Total Commander. Ctrl+T opens a new tab after
the last one, on the same directory as the one you are in, and shows it. Ctrl+W closes the tab
and shows the next one (the previous one when it was the last); the last tab of a side is never
closed. Ctrl+Tab and Alt+PgDn show the next tab, Ctrl+Shift+Tab and Alt+PgUp the previous one,
round the end. Ctrl+Tab and Ctrl+Shift+Tab need the Kitty keyboard protocol; elsewhere the
terminal sends Tab, so use Alt+PgDn and Alt+PgUp. Tab itself still switches between the two
sides. Only the active side's tabs change; Close, Next and Previous Tab are disabled while it
has a single tab.

A tab keeps its own directory, cursor, selection, sort, filter, listing mode and history. A new
tab starts with the directory, cursor, sort, hidden-files setting, listing mode and history of
the tab it was opened from, but no selection and no filter.

The tabs you do not see are not watched. A hidden tab is read again when you show it, and if its
directory went away meanwhile it climbs to the nearest folder that exists. A hidden tab follows a
rename of its folder, or of an entry it lists, made in the other tab, so it still shows the same
place under the new name, with the cursor and the selection on the same entries. A
[folder-size](#folder-sizes) count in a tab stops when the tab is hidden or closed; the sizes
counted so far stay in the tab, but a tab that is shown again is read again and keeps only the
sizes of folders that have not changed.

**The tab strip.** From two tabs on, the pane's header starts with the strip, in front of the
path. The strip takes the widest form that leaves room to spare:

1. The numbers with the names of the directories, the one shown highlighted: `1 src │ 2 docs`.
   A name longer than 16 cells is cut in the middle.
2. The same with the names cut to 6 cells.
3. The numbers alone: `1 │ 2 │ 3`.
4. The tab shown and how many there are: `2/5`.

A pane too narrow for the last has no strip. The numbers take the room of the free space, and
below that the folders in the middle of the path shrink first; the last directory of the path,
the git branch and the sort mark never give way to the strip. See
[Pane header and footer](#pane-header-and-footer) for the rest of the order.

### Mouse

The mouse is on by default. `[view] mouse = false` leaves it to the terminal, for selecting text
with it (see [Configuration](#configuration)); the setting applies live.

- A click on an entry moves the cursor there and makes its pane the active one. It ends the
  quick search, as a key that moves the cursor does.
- Ctrl+click or a right click selects or deselects the entry, like Insert; the cursor stays where
  it is. Shift+click selects the entries from the cursor to the clicked one, never `..`. A
  terminal may take Shift+click for its own selection.
- A double click acts like Enter on the entry: two clicks within 400 ms on the same cell, on the
  same entry, with the same keys held. If another entry came under the pointer in between (the
  folder was read again, the list changed), or a key was pressed, the second click is a click of
  its own; so is a plain click after a Ctrl+click or a Shift+click. A quick second click on anything but
  an entry is ignored, so a double click on F8 trashes once.
- In a pane's header, a click on a tab's number shows that tab, a click on a folder of the path
  goes there (not in the trash or in search results, whose path is not a chain of folders), and a
  click on the sort order mark reverses the order.
- A click on a key of the key bar runs that key's action, and does nothing while the key is
  dimmed; also while the quick view or info panel has the keyboard, as the key itself does. A click on the job strip opens the [jobs panel](#jobs-panel-altj). A click on the quick
  view or info panel gives it the keyboard, as Tab does; a click on a pane takes it back.
- The wheel scrolls 3 rows (in Brief mode, one column) of the pane under the pointer, without
  making it the active one; over the quick view or info panel it scrolls that. It also scrolls
  an open list: favorites, history, the palette, jobs, the sync plan and the user menu. A click
  in favorites, history, the palette or the user menu selects the row, and a double click acts
  like Enter on it; a click never scrolls the list, so the second click finds the same row.
- A question never takes the mouse: y/n questions, Delete for good?, the conflict dialog and
  text prompts are answered by keys only, and a click outside a dialog does nothing.

Not built: choosing a sort column by clicking (the Full mode has no header row), the horizontal
wheel, the back and forward buttons, and selecting by dragging.

### Sorting

Each pane has its own order. Ctrl+F3 sorts the active pane by name, Ctrl+F4 by extension,
Ctrl+F5 by modification time and Ctrl+F6 by size. The same key again reverses the order. The
first press gives the key's usual direction: name and extension from A to Z, time with the
newest first, size with the biggest first. Folders come before files, and under a size sort
they count as smaller than any file, so they stay together. `..` is always first.

Names are compared in natural order: `file2` comes before `file10`, case does not matter, and
this holds in any script. Only the ASCII digits 0 to 9 count as numbers. A pane that is not
sorted by name from A to Z shows its sort in the [header](#pane-header-and-footer). On a very
large directory the header changes at once and the entries follow when the sort is done.

A terminal that does not send Ctrl with F-keys (the Linux console) can use the
[command palette](#command-palette): "Sort by name", "Sort by extension", "Sort by time" and
"Sort by size". The initial order and the other options are set in
[`[panes]`](#configuration).

### Hidden files

Alt+. shows or hides the hidden files (names that start with a dot) of the active pane. They
are shown by default. While some are hidden, the footer reads `N of M items`.

### Filter

Ctrl+F opens a filter line (`⌕`, or `/` in ASCII mode) in the status bar. What you type is
either a part of the name, or a glob pattern when it has `*`, `?` or `[`, which then has to
match the whole name (`*.go`). Case does not matter. The pane shows only the matching
entries, folders too, except `..`. The cursor jumps to the first match as you type; Up, Down,
PgUp and PgDn move it in the pane while you type. A paste becomes one line.

Enter or Ctrl+F closes the line and keeps the filter; Esc clears it. With the line closed, Esc
in the pane clears the quick search first, then the filter. Going to another directory clears
the filter; a reload of the same directory keeps it.

The filter differs from the [quick search](#quick-search), which only moves the cursor and
leaves every entry in view.

#### Selection and hidden entries

A selected entry that the filter or the hidden-files toggle hides stays selected and is never
acted on. When the operation has other selected entries to act on, Copy, Move, Trash and
Delete permanently take only those, and say `N selected items hidden by the filter left out,
still selected`. When every selected entry is hidden, the operation refuses rather than act
on the entry under the cursor. When an operation creates or restores an entry that the
filter or the hidden files hide, the status bar says `NAME is there, hidden by …`.

## Refreshing the panes

A pane showing a local directory reads it again when the directory changes: a file that is
created, removed, renamed or written appears in the listing without a key. Twin reloads 200 ms
after the changes settle, and at most once a second while they keep coming, so a build writing
into the directory shows progress without flicker. The watch is not recursive: a change inside
a subfolder does not reload the pane, though the folder's own entry updates when the folder
itself changes. The cursor stays on its file, as after any reload.

Ctrl+R (`reread`) reads the active pane and its git status again. Use it for what the watcher
cannot see: changes made on an NFS or FUSE mount by another machine, a drive that was
unmounted, or a watcher that failed.

If the watcher cannot start, or the system's limit of inotify watches is reached, Twin says so
once in the [error log](#errors); the message names `sysctl fs.inotify.max_user_watches`, the
limit to raise. Panes then refresh only on Ctrl+R and after Twin's own operations.
`[view] watch = false` turns the watching off (see [Configuration](#configuration)).

## Working with files

### Which files an operation acts on

Copy, Move, Trash, Delete permanently and Copy Path act on the selected entries of the active pane, or on the entry
under the cursor when nothing is selected. Selected entries that the filter or the hidden files
hide are left out (see [Selection and hidden entries](#selection-and-hidden-entries)). Select with Insert. The `..` entry cannot be selected
and is never copied, moved or deleted. Starting a copy or move, or confirming a delete or a trash, clears
the selection.

The selection is dropped when the pane goes to another directory, and when its directory can no
longer be read. A reload of the same directory keeps it, also after a file was edited or its
permissions changed. A selected file that another program replaced (deleted and created again
under the same name) or removed is deselected, and the error log says how many.

If a reload leaves none of the selected files as they were (every one changed on disk or is
gone), Copy, Move, Trash and Delete refuse with `the selection changed on disk; select again`, rather
than act on the entry under the cursor. Moving the cursor to another entry (quick search included), Insert, or opening another directory ends the refusal.

If the directory a pane shows is replaced (deleted and created again, swapped for a symlink to
elsewhere, or mounted over), the next reload treats it as a new directory: the cursor goes to the
top, the selection is dropped and the error log says `PATH is now a different directory`.

Each file is checked again right before Copy, Move, Trash or Delete acts on it. One that changed since
the pane listed it is refused with `NAME changed since it was listed; reload (or re-enter the
directory) and try again`, and the rest of the batch goes ahead. On a filesystem that keeps no
creation time, a file that was only written to or had its permissions changed counts as
changed too.

### Copy and Move

Alt+C (F5) copies and Alt+M (F6) moves into the other pane's directory. Twin first checks the
whole batch without touching anything:

- **Refused entries** are reported as errors while the rest of the batch goes ahead: `..`, an
  entry copied or moved onto itself (both panes in the same directory, or the same file reached
  through a hard link or symlink), and a directory copied or moved into itself or one of its
  subdirectories.
- **Conflicts.** For every entry whose name already exists at the destination, a dialog opens
  in place of the source pane. Its title counts the conflicts (`Copy: conflict 2 of 7`), and
  the source and the destination are shown side by side with the kind (file or folder), size,
  age and date; the newer one is marked `newer` and the larger one `larger`.

  | Key | Answer |
  | --- | --- |
  | `o` | Overwrite; for a folder onto a folder, Merge |
  | `s`, `n`, `Enter` | Skip (the default) |
  | `r` | Rename: a field opens, prefilled with a free name such as `name (1).ext`; `Enter` accepts it, `Esc` goes back to the choices |
  | `u` | Overwrite if older: replace the destination only if it is older than the source (files only) |
  | `Tab` | Tick or untick `Apply to all N remaining` |
  | `Esc` | Cancel the whole batch: nothing is copied or moved, not even the entries without a conflict |

  A letter answers the one conflict shown, in either case, so Caps Lock never answers for all.
  Answering all of them takes the box: tick it with `Tab`, then press the letter (`Tab` and `s`
  skips all). `y` does nothing. `Apply to all` never crosses between files and folders, and it
  stops at a conflict it cannot answer (a rename, or overwrite-if-older on a folder), with a
  note in the dialog. When a file meets a folder, or a folder a file, the only choices are Skip
  and Rename.

  The automatic name keeps `.tar.gz` and similar endings together (`a.tar.gz` becomes
  `a (1).tar.gz`), keeps the whole name of a dotfile or a folder (`.bashrc (1)`), counts on from
  an existing ` (n)` (`a (1).txt` becomes `a (2).txt`), and avoids the names in the destination
  and the names already given to other entries of the batch. A name you type must be a file
  name, not a path, and free.

  Keys that were meant for something else cannot answer the dialog. No key counts until half a
  second has passed with no keystroke after the dialog appears, after a dialog opened over it
  closes, or after the dialog refuses or notes something; a key pressed sooner is ignored and
  starts the wait again. After each answer the next key counts only if the one before it was
  pressed at least 0.2 s earlier, so typing, or a key held down, never answers more than one
  question.

  Nothing is written until every conflict is answered; then the whole batch runs at once. If
  another dialog was opened while Twin was still checking the batch, the dialog waits until
  it closes, so keys typed into it never answer it.

  When the batch runs, a renamed entry is only ever created: it is refused if its name has
  appeared since. An overwrite or a merge is refused if the destination changed at all since the
  check, including entries added to or removed from a folder; run the copy again. Overwrite if
  older looks at the two times again right before it replaces the file.

  Compared with earlier versions, `A` no longer overwrites everything and `s` skips only the
  one conflict.

Overwriting a directory merges into it: files inside it with the same names are overwritten
without further questions, and files that exist only at the destination stay.

**Other sources.** F5 copies out of an [archive](#archives) or an [SFTP](#sftp) pane into a local
folder, and from a local pane into an SFTP pane. Move is refused to and from them (copy, then
delete what you no longer need), nothing is copied into an archive (Pack makes a new one), and
a copy between two remote panes is refused. These copies write only new names or what you chose
to overwrite, and are not undone.

**Copying** keeps permissions and modification times. Each file is written to a temporary
`.twin-copy-*` file next to its destination and renamed into place only when complete, so every
destination file ends as what was there before or as the whole new file, never half of one.
Replacing makes it a new file: it is owned by you, loses its ACLs and extended attributes, a
symlink at the destination is replaced instead of written through, and other hard links to the old
file keep the old content. Symbolic links are copied as links to the same target unless
[`[copy] symlinks = "follow"`](#configuration) is set. A copy keeps setuid only if it has the
source's owner, and setgid only if it has the source's group (see `preserve_owner`); the sticky
bit is always kept. A source that was replaced while it is copied is refused, not read through.
FIFOs, sockets and device files are refused. A directory is never copied or moved through a
symlink at the destination.

Twin also guards against the destination changing while the batch waits for your answers or runs:

- A destination that was free when the batch was planned is created without replacing anything. If
  a file appeared there meanwhile, that entry is refused with `NAME appeared at the destination;
  nothing was overwritten`, and the newcomer stays.
- A destination you approved overwriting is replaced only if it is still the file Twin saw. If
  another program replaced it, the entry is refused with `NAME at the destination changed since the
  batch was planned; nothing was overwritten`.
- In a directory merged into an existing one, an entry that is the same file as its source (a
  symlink into the destination, for example) is refused, as it is at the top level.
- A temporary file that another program replaced at the destination before it was renamed into
  place is refused with `NAME was replaced at the destination by another program while it was
  being copied; it was not copied`, and a move keeps its source.
- Free space is checked before anything is copied. If the destination does not have room, nothing
  is copied and the error says what is needed and what is free.

A copy that fails or is cancelled keeps what it completed: the files copied before stay, including
those of a directory copied in part. The error log has one line for each file that was not copied.

**Moving** renames within a filesystem, which happens whole or not at all. Across filesystems (to
a USB stick, for example) Twin copies each item, flushes every file to disk as it is written, and
removes the sources only at the end of the batch, after flushing the destination filesystems once
more. A source is removed only if it and its copy are both unchanged since the copy; otherwise the
source is kept and a message says so. If any part of an item fails, what the move created for that
item is removed again and its source is kept whole. Files are told apart by device, inode, change
time, size and modification time. FAT, exFAT and FUSE filesystems (USB sticks) renumber files, so on
either side of such a move only the size and the modification time (within 2 seconds) are
compared. Hard links inside a moved tree are handled: removing one name does not make the other
count as changed. A directory moved onto an existing directory is merged into it entry by entry,
each entry moved this way. If one fails, the merge stops there: the entries moved before it stay
moved and the rest stay in the source.

Quitting cancels a running copy or move, removes its temporary files and waits up to 5 seconds
for that cleanup. See [Jobs](#jobs) for what Quit asks first.

**Mount points.** A copy or move does not walk into a mount point inside a source tree, as
`cp -x` does not: the entry is skipped with `NAME is a mount point; skipped`, and the rest goes
ahead. A cross-filesystem move of a tree that holds a mount point is rolled back and its source
is kept.

When a batch finishes, both panes reload. A pane whose directory was moved away goes up to the
nearest directory that is left, and says so. A failed entry does not stop the rest of the batch, and
each failure goes to the error log. A copy or move is a [job](#jobs) and runs in the background.

Every walk through a tree (copy, move, merge, counting sizes, rename, undo) goes through folders
Twin has opened and checked, one level at a time, and reads, writes and removes entries relative
to those open folders, never by a path joined from names. Another user who can write into a folder
being copied or moved therefore cannot redirect Twin outside it by swapping a folder for a
symlink or for another folder. A source folder swapped for another while the batch runs is
refused with `NAME: its folder changed since it was copied`, and a move keeps the source. A copy
into a folder that lies inside its own source, reached through a bind mount for example, is
refused. Delete, including delete in the trash browser, works the same way.

Known limits of the copy engine:

- Deleting a tree hundreds of levels deep can fail when the limit of open files is low.
- A folder swapped in the instant between Twin's last check and the rename that places a file is
  still possible.
- Inside an approved merge, entries are replaced without a check that each is still the file Twin
  saw; only the same-file check applies.
- A partial copy on FAT whose inode number changed may be left after a failed item of a
  cross-filesystem move.
- If a hung device does not answer within the 5 seconds Twin waits on quit, a `.twin-copy-*`
  temporary file may stay at the destination. Twin says so on stderr.

### Rename

Shift+F6 or Alt+R renames the entry under the cursor in place, in its own folder. On an
[SFTP](#sftp) pane it renames one entry on the server, never over a name that is taken, and
multi-rename is refused. The prompt is
filled with the current name, with the cursor before the last dot, so typing replaces the name
and keeps the extension; for a folder, and for a name like `.bashrc` whose only dot starts it, the
cursor is at the end. Enter renames, Esc cancels. The rename is a [job](#jobs) and the cursor
follows the entry to its new name; a pane showing the same folder, or standing inside a renamed
folder, follows it too.

These are refused, and nothing is touched: an empty name, `.`, `..`, a name with a `/`, a name of
more than 255 bytes, the unchanged name (`Not renamed: the name is unchanged`), and any name that is
taken. Taken includes a dangling symlink and another hard link of the same file. A rename never
replaces anything, even a file that appears under the new name while the job waits, and never
copies: it is one rename in one folder. A symlink is renamed itself and its target is not
touched. Rename works on the local filesystem only. The folder must still be the one the pane
listed, and the entry the one that was listed; otherwise it says to reload.

A name with characters the terminal cannot show is offered with `?` in their place, and the prompt
says so. Enter without editing changes nothing; an edited name is taken as typed.

A case-only rename (`Foo` to `foo`) works on case-insensitive filesystems (FAT, exFAT, casefolded
folders) through a temporary `.twin-rename-*` name in the same folder. If both steps fail, the
error says what the entry is now called.

[Undo](#undo) renames it back (`Undo: rename b back to a? (y/n)`). It is refused if the old name is
taken or the item is no longer the one that was renamed.

With two or more entries selected, Rename opens [Multi-rename](#multi-rename) instead.

### Multi-rename

Ctrl+M opens a dialog in place of the active pane that gives new names to the selected entries, or
to the one under the cursor, all in one folder. Ctrl+M needs the Kitty keyboard protocol: a
terminal without it sends Enter for it, so there use Rename (Shift+F6, Alt+R) with two or more
entries selected, or the palette entry "Multi-Rename". It works on the local filesystem only.

The dialog has a name mask and an extension mask (both start as `[N]` and `[E]`, which keep every
name), find and replace, a Regex box, a Case setting and the counter's start, step and width. Under
them a table lists each old name and the new one, made again at every key.

Placeholders in the masks:

| Placeholder | Is |
| --- | --- |
| `[N]` | The name without its extension |
| `[E]` | The extension, without its dot |
| `[C]` | A counter: the start for the first entry, plus the step for each next one, in the pane's order |
| `[P]` | The name of the folder; empty in the root |
| `[N3]` `[N2-5]` `[N4-]` | The 3rd character, the 2nd to the 5th, the 4th to the end; `[E]` takes them too |
| `[[]` `[]]` | A literal `[` and `]` |

Characters are counted as Unicode code points, not terminal cells or grapheme clusters. The
extension is what follows the last dot. A folder has none, nor has a name like `.bashrc` whose
only dot starts it, nor `file.`, which keeps its dot in `[N]`. The new name is the name mask, then a
dot and the extension mask if that is not empty. Find and replace then work on that whole name:
plain text, or with the Regex box a Go regular expression, whose replacement may use `${1}` for
group 1. Case is `unchanged`, `lower`, `UPPER` or `Title`; Title makes a capital at the start and
after a space, `_`, `-`, `(` or `[`, never after a dot, and the rest small. The counter's start and
step go from -1000000000 to 1000000000 and its width, the digits it is padded to with zeros, from
0 to 10.

A new name that cannot be used is marked `!` in the table, with the reason: not a valid name (empty,
`.`, `..`, a `/`, over 255 bytes), the same as another entry's new name in the batch, the name of an
entry that is not renamed (an unchanged name keeps its name), a name taken by another entry of the
folder, or a rule that would change a name that is not valid UTF-8, whose bytes Twin cannot show. A
mistake in the rule itself (a placeholder it does not know, a regular expression that does not
compile) is said above the table. Enter runs only when nothing is marked; otherwise it says so
and the dialog stays open. Entries whose name does not change are left out.

Keys in the dialog:

| Key | Does |
| --- | --- |
| `Tab` `Down` / `Shift+Tab` `Up` | Next / previous field |
| `Space` `Left` `Right` | Switch the Regex box; cycle the Case |
| `PgUp` `PgDn` | Scroll the table |
| `Enter` | Rename, when no name is marked |
| `Esc` | Close without renaming |

The rename is one [job](#jobs). Nothing is replaced: every entry is renamed with no-replace
semantics and checked against the listing again right before. Swaps and cycles (`a` to `b` and `b`
to `a`) go through a temporary `.twin-rename-*` name. If a rename fails, an entry changed, or the job
is cancelled, every rename already done is put back, in reverse, and the error says so; what could
not be put back is named, for example `a is now called .twin-rename-x`. The cursor and selection
follow the entries to their new names in every pane and tab that shows the folder.

[Undo](#undo) is one step for the whole batch: all the entries go back, or none do.

### Trash

F8 and Delete move the selected entries, or the one under the cursor, to the freedesktop
trash at once, without asking, as a [job](#jobs). Alt+D (Trash (Ask), `trash_ask`) always asks
first, `Move NAME to the trash? (y/n)`: a terminal sends Alt+D as Esc and then d, so an Esc
pressed just before a `d` (to end a quick search and start another) can arrive as Alt+D. While the quick search has text, Delete edits
the search instead. Only a batch of more than 100 items asks first: `Move N items to the trash?
(y/n)`. Nothing is copied: an item goes by rename into the home trash
(`$XDG_DATA_HOME/Trash`) when it is on the home filesystem, and otherwise into the trash of its
own filesystem, `.Trash-$uid` at the top of the mount. A symbolic link is trashed itself, never
what it points to. A trash that cannot be created because of permissions, a full disk, a quota or
an I/O error is a plain error in the error log; nothing is then offered for deletion.

Items on a filesystem that has no usable trash are listed, with the trash Twin tried and why it
cannot be used, in a panel `Delete for good?`. That happens only when the move to the home trash
would cross filesystems, no trash exists at the top of the filesystem and none can be made
there, or the trash fails the safety checks (for example a symlink in its path). Shift+Delete
(or Shift+F8) deletes them permanently; Esc, Enter or `n` keeps them, and the kept items are
selected again. Because the panel comes up by itself, a key counts only after 0.5 s without any
keystroke, and then only 0.2 s after the one before, so typing or a held key never answers it.

Trash jobs into the same trash run one after another, and wait behind any job that touches that
trash. [Undo](#undo) puts trashed items back.

#### Trash browser

Alt+F, then `Trash`, opens the trash in the active pane. It is one merged listing of the home
trash and of the trash of every local filesystem (`.Trash-$uid` or `.Trash/$uid` at the top of
the mount); network and FUSE mounts are not searched. The age column is the time since the item
was trashed, and an origin column, the folder it came from, replaces the permissions at the top.
A `!` marks a broken record, for example a `.trashinfo` that cannot be read or one without its
file; the status line says what is wrong, and for any item it adds `from <path>` and
`trashed <date>`. A trashed folder can be entered and its files viewed. Esc, Backspace or `..` at
the top go back to the directory the pane came from. The trash panes are not watched: press
Ctrl+R to read the trash again.

| Key | In the trash |
| --- | --- |
| `Alt+Z` | Restore the items to where they were. Nothing is overwritten: an item whose place is taken stays in the trash and is an error. If its folder is gone, Twin offers the other pane's folder instead, in a `y`/`n` question |
| `F5` | Copy out to the other pane's folder |
| `F3` | View |
| `Shift+F8` | Delete from the trash for good, after asking |
| `F6` `F7` `F8` | Refused or explained: move and new folder say the trash is read-only, Trash says the items are in the trash already |

Copying out never follows symbolic links, whatever `[copy] symlinks` says. Nothing can be copied or moved into the trash. Restore and delete work only on whole items at
the top of the trash, not on what is inside a trashed folder. Restore and delete run as
[jobs](#jobs).

The action `empty_trash` (in the command palette; bind a key to it in `[keys]`) counts what is
in the trash first, as a job that the jobs panel can cancel. It then opens a panel with the number
of items, their size and the trashes, which only Shift+Delete or Shift+F8 confirms. It removes
only what it counted: an item trashed since stays. Items deleted, restored or emptied from the
browser are dropped from the [undo](#undo) stack, so Undo never offers them.

Every `y`/`n` question ignores a `y` typed within 0.5 s after a key it ignored, so a key typed
on never answers one that came up by itself. Saying no is never held back: `n` and Esc always
answer at once (in the conflict dialog Esc and the skip keys do; in the "Delete for good?" panel
Esc, Enter and `n` do).

### Delete permanently

Shift+Delete (Shift+F8) always asks `Delete NAME? (y/n)`, or `Delete N items? (y/n)`. For a
folder it asks `Delete folder NAME and everything in it?`, and for several items it says how
many are folders. A symbolic link to a folder counts as a link: only the link is deleted. `y`
deletes; `n` or Esc cancels. **This is permanent.** (An [SFTP](#sftp) pane has no trash, so F8 asks the same question and
deletes for good too.) Directories are deleted
with everything in them. A delete is a [job](#jobs), cancelled between entries. A symbolic link
is removed itself, never what it points to, and a mount point is never entered: `NAME is a mount
point; not deleted`, and what is mounted there stays. Each file that cannot be deleted is its own
line in the error log, naming the path inside the folder, and the others are still deleted. A
cancelled or failed delete says `deleted in part` only when something was removed. After
a delete the cursor goes to the nearest entry that is still there, the one below first. A pane
inside a deleted directory goes up to the nearest one that is left.

Shift+F8 needs a terminal that reports Shift with a function key. The Linux console and rxvt
send F20 for it, which Twin cannot tell from F20. Shift+Delete works everywhere.

### Undo

Ctrl+Z undoes the last move, rename, trash, new folder or links made, after asking, for example `Undo: move 3
items back to /x? (y/n)` or `Undo: rename b.txt back to a.txt? (y/n)`. Twin keeps the last 50 of
these. With nothing to undo it says `Nothing to undo`. While a move, rename, trash, link or undo job is
still running it says `Undo waits until this is over:
TITLE`, since the operation that job will record is not on the stack yet. A copy, a permanent
delete, a change of permissions or owner, and an undo itself cannot be undone, and there is no redo.

Undo runs as a [job](#jobs) and checks each item again right before it acts on it:

- What is at the place the operation left must still be the file it put there. An item that was
  replaced or changed since stays where it is.
- A moved item goes back only into the folder it came from. If that folder is gone, is a
  different folder now, or has become a link, the item is not moved back.
- Nothing at the original place is ever overwritten. If something is there now, the item stays.
- A new folder is removed only while it is the same folder and empty.
- A link is removed only while it is still the link that was made (the same symlink with the
  same text, or the same file for a hard link), in the folder it was made in. Undo never removes
  a file's last name: a hard link is taken away only while the file keeps another name.

An item that fails a check stays where it is, is a line in the error log, and the others are
still undone. The prompt says what cannot be put back: files a move overwrote are gone, and
folders a move merged into existing ones are not undone. Undoing a move across devices is a full
move job, copied and verified like any other move. It uses `verify` and `preserve_owner` from
`[copy]` but never follows symlinks, whatever `symlinks` says.

### Permissions, owner and links

These five commands are in the command palette (F9) and have no key; bind one with its name in
`[keys]` (`chmod`, `chown`, `symlink`, `symlink_relative`, `hardlink`). They work on the
[targets](#which-files-an-operation-acts-on) of the active pane, on the local filesystem only, as
[jobs](#jobs).

**Permissions** opens a grid in place of the active pane: read, write and execute for the owner,
the group and others, then setuid, setgid and sticky. Move with the arrows (or `h` `j` `k` `l`)
and press Space or `x` to turn a box through `[x]` (set), `[ ]` (clear) and `[-]` (leave as it
is). With several targets a box is `[-]` when they differ on it. Only the boxes you change are
applied, so a bit changed on disk since the listing is not put back. Typing octal digits fills
the grid: four digits set the whole mode, three set the permissions only and keep setuid, setgid
and sticky as they are; Backspace takes a digit back. Enter applies, Esc closes. Since only what
differs from the listing is applied, typing the mode the target already has (`644` on a file
listed `rw-r--r--`) and pressing Enter says "nothing to change"; when the job finds every entry
already as asked, it says so.

`r` makes the change recursive when a target is a folder. There are then two grids, Folders and
Files (Tab goes between them), and both start at `[-]`, so nothing changes until you ask:
setting `x` on Folders only is chmod's `+X`. A recursive change of a mount point is refused:
change it alone, without `r`. A recursive change never goes into another mount inside the tree;
that entry is skipped and reported. Permissions refuse a symlink, which has no permissions of
its own, and skip the symlinks inside a tree; they are never followed.

**Owner** asks for a user and a group, each a name or a number; an empty field keeps it as it
is. Tab and the arrows move between the fields and Recursive, Space ticks it, Enter applies. The
user starts as the targets' owner when they share one. Owner changes a symlink itself, never
what it points to. A recursive change skips another mount inside the tree, as above. Changing
the owner to another user usually needs root.

Permissions and owner are not undone: the old values can differ entry by entry and are not kept.

**Symlink**, **Relative Symlink** and **Hard Link** make a link in the other pane's folder to the
entry under the cursor, or to each selected one, under the same name. With one target the name
can be edited first. A link never replaces anything: a name that is taken is refused and
nothing there changes, and so are two links of one batch with the same name. A Relative Symlink
holds the path from the link's folder to the target, both with their symlinks resolved, so it
keeps working when the two folders move together. A Hard Link is made on one filesystem only
(otherwise Twin says so and suggests a symlink) and never to a folder; a symlink is hard-linked
itself, not what it points to.

[Undo](#undo) (Ctrl+Z) removes the links a command made, while each is still the link that was
made, and never removes a file's last name.

### Pack

Alt+F5 packs the [targets](#which-files-an-operation-acts-on) of the active pane into a **new**
archive in the other pane's folder, as a [job](#jobs) with its progress in the strip (pause and
cancel it from the jobs panel). Twin never changes an archive that exists and never writes over
a name that is taken.

The dialog asks for the name and the format: zip, tar.gz, tar.zst or tar. The name starts as the
target's name (or, for several, the folder's name: on search results, the folder searched) with the format's extension. Tab and the up
and down arrows move between the name and the format; on the format, left and right choose it,
and the name's extension follows. A name with no extension of the format gets it (`backup`
becomes `backup.zip`; `.tgz` and `.tzst` are kept for tar.gz and tar.zst). Enter starts the job;
a name the other pane already lists, or one that is not a plain file name, is refused in the
dialog. Esc closes it.

What goes in:

- Folders with everything in them, empty ones included. Names are stored relative to the
  active pane's folder, with `/` between folders, never absolute and never with `..`. A name
  that is not valid UTF-8 keeps its bytes (a tar writes it in GNU format; a zip leaves its UTF-8
  flag off).
- Symlinks are stored as links, with their target as it is; they are never followed, not even
  a target that is a link to a folder.
- A file with several hard links is stored once in a tar, the other names as hard links to the
  first; a zip has no hard links and stores the data again.
- Permissions (with setuid, setgid and sticky) and modification times (whole seconds in a tar);
  a tar also keeps the numeric owner and group.

What is left out, each named in the [log](#errors), the archive still made and the job shown as
failed: devices, FIFOs and sockets; a folder on another mount inside a target (a target that is
itself a mount point is packed); an entry that cannot be read; a file that holds more or less
than its size says (files of `/proc` and `/sys` list sizes that are not what they hold). When
everything is left out, no archive is made. The archive being written is never packed into
itself, so a folder can be packed into itself.

A file that changes while it is read (its size or modification time) fails the whole pack, so
an archive never holds half of a file that was being written: pack again once it is still.

The archive is written to a temporary `.twin-pack-*` file in the destination folder, flushed to
disk and only then given its name, never replacing anything: if the name was taken meanwhile,
the pack fails and what is there is kept. A cancelled or failed pack removes its temporary file
and leaves nothing. Twin checks the free space first for a plain tar; a compressed archive's size
is not known beforehand, and a full disk fails the pack with the folder named. The destination
must still be the folder the other pane listed, and the targets the entries listed. The panes
may be on the local filesystem or (the active one) on search results, whose items are packed
under their own names (two with one name are refused). Pack is not undone: it only adds a file,
which you can delete.

### Jobs

Copy, move, trash and delete run as background jobs, so Twin stays usable while they work.

- **Progress.** The job strip sits between the panes and the status bar, with one line for
  each job that is running, paused, queued or held, for example
  `⟳ copy 3/10 → /mnt/usb  ━━━━━━━╸───  58%  42 MB/s  12s left`: the state's glyph, the kind,
  files done of the total, the destination (a trash job has none), a bar, the percentage, the
  throughput and the time left. A job that has just ended stays for 4 seconds, `✓` for done and
  `⊘` for cancelled; one that failed stays for 8 seconds and reads `N errors — Alt+J`. With more
  than 3 jobs, or on a terminal too short for a line each, the strip is one summary line for all
  of them. With no job it is not there. On a short terminal the key bar goes before the strip,
  and the strip before the status bar. On `TERM=linux` and `TERM=dumb` the glyphs are ASCII.
  The [jobs panel](#jobs-panel-altj) has the details and the keys.
- **Order.** Jobs start in the order they were added, at most `[jobs] concurrency` at a time
  (see [Configuration](#configuration)). A job that touches a path an earlier unfinished job
  touches waits for it: the same path, a path inside it, or one that contains it. Paths are
  compared by their real location, so a symlink, a bind mount or a hard link to the same thing
  counts, and names below a shared directory are compared without regard to case, which a
  case-insensitive filesystem needs. A job that touches nothing in common starts at once.
- **Quitting.** Quit (Alt+Q, F10, Ctrl+C) with jobs active asks `N jobs running, M queued: quit
  and cancel them?`. Yes cancels them all and waits up to 5 seconds for their cleanup. SIGHUP and
  SIGTERM cancel without asking and wait the same time.

### Jobs panel (Alt+J)

Alt+J opens the jobs panel in place of the active pane. It lists the jobs that are not over, in
the order they were added, then the finished ones, newest first, and follows them as they
progress. Each job takes three lines: its title; its state, a bar, the percentage and the bytes
done of the total (a queued job says `waits for its turn`, a held one `waits until resumed`); and
its files done of the total, the throughput, the time left, the time taken, the number of errors
and the entry it works on. The time taken includes the time paused.

| Key | Action |
| --- | --- |
| `↑` `↓` or `k` `j` | Move the cursor |
| `PgUp` `PgDn` | Move by a page |
| `Home` `End` | First or last job |
| `p` or `Space` | Pause or resume the job; hold a queued job, or release a held one |
| `c` or `Delete` | Cancel the job |
| `Enter` | Show the errors of the job |
| `x` | Clear the finished jobs from the list |
| `Esc`, `q` or `Alt+J` | Close |

Cancelling a running or paused job asks `y`/`n` first. A job that is still waiting is cancelled
at once, since it has touched nothing. A held job does not start until it is released.

Enter replaces the list with the job's errors, which scroll with the keys above; Esc, Enter or
Backspace go back to the list.

### Opening and editing files

Enter on a file opens it with the program of the first `[[open]]` rule that matches it (see
[Open rules](#open-rules)), or else with `xdg-open`. A program with a window starts
detached: Twin does not wait for it. If it fails within a second, the error log says so, and for
`xdg-open` it explains the exit code: 2 is "not there", 3 is "no program to open it with (add an
[[open]] rule)", 4 is "the program that opens it failed". A program that fails later is not
noticed. A rule with `terminal = true` runs in Twin's terminal instead, like the editor. A zip
or a tar is entered rather than opened, unless a rule matches it by name: see
[Archives](#archives).

Every program Twin starts (an opener, the editor, the user menu, the shell, a plugin,
`udisksctl` in the terminal) gets Twin's environment with only the absolute entries of `PATH`:
an empty entry, `.` or any relative one would be the folder the pane shows, so a program left
there by anyone (a `grep`, an `exo-open`) would run in place of yours. Without `PATH` they get
`/usr/local/bin:/usr/bin:/bin`. A literal `~/bin` is dropped too (a shell expands `~` in `PATH`,
the system's program lookup does not): write it as `$HOME/bin` where you set your `PATH`.

F4 and Alt+E edit the file under the cursor with `$VISUAL`, else `$EDITOR`, else `vi`. The editor
runs in Twin's terminal; Twin is suspended meanwhile, and when the editor exits Twin comes back
and reads both panes again. A non-zero exit is reported in the error log.
A file that changed since it was listed is refused.

- The variable may carry arguments (`code -w`, `emacs -nw`). They are split into words like a
  shell does, with quotes and backslashes, but the line never runs through a shell: nothing is
  expanded, so `$HOME`, `~` and `*` reach the editor as written.
- Only a regular file on the local disk can be edited. A folder, a FIFO, a device, a file of
  another source and anything in the trash are refused; copy a trashed file out first.
- The path goes to the editor as an absolute path, without `--` before it: not every program
  accepts `--`, and a path that starts with `/` is never taken for an option.

Shift+F4 asks for a name in the status bar, creates an empty file with that name in the active
pane's directory, puts the cursor on it and opens the editor. It never replaces anything: a name
that is taken, also by a broken symlink or by a file that appears while the prompt is open, is
refused. There is no Alt alias, because some terminals (the Linux console) do not send Shift+F4.
Bind it with `new_file = ["..."]` in `[keys]`, or use the command palette.

### Archives

Enter on a zip or a tar (`.tar`, `.tar.gz`, `.tgz`, `.tar.bz2`, `.tar.xz`, `.tar.zst` and the
like) enters it: the pane shows its files and folders as it shows a folder, and the header
reads `name.zip:/folder/inside`. "..", Esc or Backspace at its top go back to the folder the
archive is in, with the cursor on it. A zip or tar inside it is entered the same way, and left
to the outer archive; at most four archives deep.

- What Enter enters. A file named as a zip or a tar, whose content is one; a compressed file
  (`.gz`, `.bz2`, `.xz`, `.zst`) with a tar inside; or a file with no such name whose content
  is a plain zip or tar. A `.jar` and the documents that are zips inside (`.docx`, `.odt`,
  `.epub`) open with their program, and so does a single compressed file (`notes.txt.gz`). A
  7-Zip archive (`.7z`) is entered when 7-Zip is installed (`7zz`, or `7z` / `7za` from p7zip);
  without it, it opens with its program and a notice says what to install. Inside an archive,
  a file is entered by its name alone. An
  `[[open]]` rule whose `match` names the file and that has no `mime` opens it instead (a rule
  with a `mime` does not), and `[archives] enter = false` turns entering off.
- Reading. Twin reads the archive's list of files once, in a job: a compressed tar is unpacked
  whole for it, which the job strip shows and Alt+J can pause or cancel. The pane is not
  watched; Ctrl+R looks at the archive and reads it again if it changed, staying in the folder
  you are in. A file of an archive that changed since it was read is refused until then.
- What you can do. Archives are read-only: view (F3), quick view, info, and copy out (F5) into
  a local folder. Move, delete, rename, edit and the rest are refused. A copy out never writes
  outside the folder you copy into: a file's mode keeps only its permission bits (no setuid),
  devices and FIFOs are skipped, symlinks are made as they are stored, and a file that unpacks
  to another size than the archive says, or fails its checksum, is not put in place.
- Copying out of a tar. The files are copied in the order the tar holds them, so a compressed
  tar is unpacked once, from its start, for the whole copy: a folder, a selection in any order,
  or everything at the top. The job's progress counts what is unpacked on the way past files
  you did not choose, and its line says `(unpacking up to it)` while that takes long. A hard
  link, or a folder whose files are spread through the tar, unpacks it again from the start,
  at most 8 times in one copy: a file that would need more is an error line, and copies on its
  own. A
  tar damaged halfway gives the files before the damage; each one after it is an error line. An
  archive replaced or changed during the copy refuses the files not copied yet.
- Odd entries. A name with a `..` part or a NUL byte is left out, a name that starts with `/`
  is read from the archive's top, the last of two entries with one name is the one listed (as
  tar extracts them), and a folder wins over a file of its name. The archive's top says what
  it left out, in the error log. A hard link of a tar lists as a copy of the file it links to.
  Encrypted zip entries, zip methods other than store, deflate, bzip2, zstd and xz, and sparse
  tar files are listed but cannot be read.
- An archive inside an archive is copied to an unnamed temporary file (in `$XDG_RUNTIME_DIR`,
  else the temporary folder), at most 1 GiB, which goes when you leave it and Twin no longer
  holds it.
- 7-Zip archives are read by the 7-Zip program, never by Twin itself: it gets the archive as an
  open file, not a path, writes nothing to disk (files are only written by Twin's copy out),
  runs with no shell, in its own process group, with memory and CPU limits, and is stopped on
  a cancel. Each file is asked for by its exact name and checked against the size and checksum
  the listing gave. A file that 7-Zip cannot be asked for alone (stored under a path such as
  `./a` or `/a`, or a name stored twice) is listed but cannot be read, and so are encrypted
  files, and so is a name with a carriage return; an archive whose names are encrypted is
  refused. An entry marked as a folder that has data is left out, and the archive's top says
  so. The targets of the first 64 symlinks (8 in a solid archive) are read; later ones are
  listed with no target and are not copied.

### Shell

Ctrl+O runs your shell in the active pane's folder, in Twin's terminal: Twin is suspended until
you exit the shell, then it reads both panes again. The shell is `[shell] program` of the
config, else `$SHELL`, else `/bin/sh`.

- It starts only while the folder is still the one the pane lists; a folder replaced since is
  refused, and Ctrl+R reads it again.
- On the trash or on search results, which are not folders on disk, it starts in the local
  folder the pane came from (in your home folder if the pane was never on a local folder), and
  the status bar says so when Twin returns. Any other source is refused.
- Its environment is Twin's without `CDPATH`, with only the absolute entries of `PATH`, with
  `PWD` set to the folder and `TWIN_SHELL_LEVEL` one more than Twin's (1 in a shell of a Twin started from a plain
  terminal). A Twin started with `TWIN_SHELL_LEVEL` set says once that it runs inside a Twin
  shell: exit that shell to get back to the Twin below rather than starting another.
- The shell's exit status (that of the last command in it) goes to the error log only.

### Splits in tmux and zellij

When Twin runs in a pane of tmux (3.0 or later, the command parser Twin was checked against)
or zellij, the shell and the editor can run in
a new pane of it rather than in Twin's place: Twin keeps running. The command palette's
**Shell Split** (`shell_split`) and **Edit Split** (`edit_split`) always do this, and say why
when they cannot. With `[shell] split = "auto"`, Ctrl+O, F4 and Shift+F4 do it too whenever
Twin is in a multiplexer's pane, and run in Twin's terminal as before when it is not.

- Twin counts as in tmux only when `$TMUX` is set and the tmux pane `$TMUX_PANE` is Twin's own
  terminal; it counts as in zellij only when `$ZELLIJ` and `$ZELLIJ_SESSION_NAME` are set and
  Twin's terminal is a pane of that zellij session. A `$TMUX` or `$ZELLIJ` inherited by another
  terminal started from a multiplexer does not count. Twin looks once per session (again
  after a failure that may pass, such as a timeout).
- A split also needs an `env` that takes `-C` (GNU coreutils 8.28 or later): the new pane
  starts in `/` and `env -C` changes to the folder, so a folder that cannot be entered fails
  instead of starting somewhere else. Twin checks first that the folder can be entered, and
  says so if not.
- The same checks as Ctrl+O and F4 come first (the folder or the file must still be the one
  listed; on the trash or search results the shell starts in the folder the pane came from).
- The program runs with its arguments as they are, never through a shell, with the
  multiplexer's own environment, `PWD` set to the folder and no `OLDPWD`, `CDPATH` or
  `TWIN_SHELL_LEVEL`: a split is next to Twin, not a Twin shell below it. Twin finds the program
  itself, over the absolute entries of its own `PATH`, runs it by its full path and gives it that
  `PATH`, so the multiplexer's `PATH` never finds a program in the folder.
- tmux reads an argument that ends in `;` as the end of a command, so a folder or a file whose
  name ends in `;` cannot go to a tmux split: Edit Split and Shell Split refuse it, and with
  `auto` the program runs in Twin's terminal.
- Twin is not told when the program in the split ends: the panes follow the changes through
  the automatic refresh (`[view] watch`), or Ctrl+R reads them again. Twin stays usable
  meanwhile, so the file open in a split's editor can be moved, renamed or deleted in Twin;
  the editor then saves to the path it opened.
- A tmux pane closes when its program exits. A zellij pane stays, showing how the program
  ended (an error included); close it with Ctrl+C.
- zellij's default keys take Ctrl+O (its session mode), so Ctrl+O never reaches Twin in
  zellij: use **Shell Split** from the palette, or give `shell` another key in `[keys]`.

### Command line

`:` (while the quick search is empty; once it has text, `:` types into it) or Alt+X (always)
opens a command line in the status bar, after a prompt with the active pane's folder
(`~/src/twin ❯`, or `>` on the Linux console). Type a line for your shell and press Enter: it
runs in the active pane's folder, in Twin's terminal, as Ctrl+O's shell does, and both panes are
read again after it.

| Key | Does |
| --- | --- |
| Enter | run the line; with nothing typed, close |
| Esc | close, keeping the line: the next `:` finds it as you left it |
| Ctrl+U | delete what is before the cursor, as in bash |
| Ctrl+Up, Ctrl+Down | the previous and next line of the history; past the newest is the line you were typing |
| Tab | right after a word: complete it as a path (see below); elsewhere, switch the active pane (the prompt follows), which does nothing while quick view or info is on |
| Shift+Tab | while Tab goes through the matches of a completion: the previous match |
| Alt+Enter | type the names of the selected entries, or of the entry under the cursor, at the cursor (see [Inserting names](#inserting-names)) |
| Ctrl+X | the insert menu: `p` the active pane's folder, `P` (or Ctrl+P) the other pane's folder, `t` the names of the selection (as Alt+Enter), `T` their full paths, `n` the name under the cursor; Esc or Ctrl+X closes it |
| Left, Right, Home, End, Ctrl+A, Ctrl+E, Alt+Left, Alt+Right, Ctrl+Left, Ctrl+Right | move the cursor |
| Backspace, Delete, Ctrl+H, Ctrl+D, Ctrl+W, Alt+Backspace, Ctrl+K | delete |

Any other key does nothing while the line is open: no F-key or other key of an action reaches
the panes behind it. A paste goes into the line, as it is or not at all: a paste of more than
one line, or with a tab, a control character or bytes that are not text (which the line could
not hold as they are), is refused, and the line says so. An error or a notice that comes while
the line is open waits for it to close.

- The line runs in the shell Ctrl+O runs (`[shell] program`, else `$SHELL`, else `/bin/sh`),
  with `-i` (and `+m` but for fish), through a short fixed script: the line and the folder are in
  the environment (`TWIN_LINE`, `TWIN_DIR`), never in the shell's own command text, and `eval`
  reads the line as the shell would read it typed. `-i` makes the shell read its startup file
  (`~/.bashrc`, `~/.zshrc`, fish's `config.fish`), so your aliases and functions work. If the
  startup file changes folder, the script goes back to the pane's folder with the shell's
  builtin `cd` (never a `cd` function or alias of yours, such as zoxide's), and runs the line
  only if that is still the folder Twin checked; otherwise it prints `twin: ... is not the
  folder Twin checked; nothing was run` and exits with status 125. `TWIN_LINE` and `TWIN_DIR`
  are taken out of the environment before the line runs, so the commands it starts do not see
  them. `+m` keeps zsh and sh from job control, so a command stays in Twin's process group. Ctrl+Z
  then depends on the shell: with bash the command alone is stopped and ends (status 148) and
  Twin stays; with zsh and fish all of Twin is stopped, and `fg` in the shell Twin was
  started from brings it back. A
  shell Twin does not know (other than sh, dash, ash, ksh, mksh, bash, zsh and fish) runs
  `SHELL -c LINE` alone, without your startup file.
- `!` is not history expansion here, even under `-i`: bash and zsh expand history only in lines
  they read at their own prompt, never in a `-c` line, so `echo hi!` prints `hi!`. History is
  Twin's (Ctrl+Up), not the shell's. Your startup file runs for every line: it can tell Twin's
  commands by `TWIN_COMMAND=1` in the environment and skip what only a prompt needs, such as a
  greeting or a slow prompt theme.
- After the command Twin waits for Enter ("Press Enter to return to Twin", with the exit status
  when it failed), so you can read the output; Ctrl+C stops the command, not the wait. The status shown for a
  stopped command is the shell's own (often 130, but bash may report 1), not one Twin picks.
  `[shell] pause = false` comes back at once, and a failing exit status shows in the status bar.
- The environment is Ctrl+O's (no `CDPATH`, `PWD` the folder, `TWIN_SHELL_LEVEL` one more) with
  `TWIN_COMMAND=1`. A Twin started from such a command does not pass `TWIN_COMMAND`, `TWIN_LINE`
  or `TWIN_DIR` on to its Ctrl+O shell or its menu commands.
- It runs in the folder the line was typed for. If the active pane shows another folder by the
  time you press Enter (a reload went up to the parent because the folder was removed, or it
  was replaced), Enter does not run the line: it closes, the status bar says why, and the line
  is kept, so the next `:` shows it with the prompt of the folder it would now run in. The folder must also still be the one the pane
  lists when the command starts (a folder replaced since is refused, and the line is kept for
  the next `:`; Ctrl+R reads it again); the shell starts in the folder Twin checked, through
  an open handle, not by its path again.
- On the trash or on search results, which are not folders on disk, the line runs in the local
  folder the pane came from, and the status bar says so when Twin returns. On another source it
  is refused and kept.
- Keys pressed while a command runs (or while you read its output) are dropped when it ends,
  so they never act on the panes; the same holds for Ctrl+O, the editor and the user menu.
  `Ctrl+\` stops a command (SIGQUIT) without stopping Twin.
- Tab right after a word completes it as a path, as bash does. Only a word that ends at the
  cursor completes (the cursor at the end of the line, or before a blank or an operator such
  as `;` or `|`); with the cursor inside a word, Tab does nothing and says so. A path is
  relative to the folder the line runs in (on the trash or search results, the folder the pane
  came from), never to where an earlier `cd` in the same line would go; or absolute; or below
  home after an unquoted `~/` (a lone `~` becomes `~/`; `~user` is not completed). The path is
  read as the system reads it, as your command will: `link/../` is the parent of the folder
  the link points to, unlike a plain `cd`, which Twin cleans as text. With one match, the whole
  word is replaced by the name, with `/` after a folder (or a link to one), and a space after a
  file when the cursor is at the end of the line; what you type next adds to the word. With
  bash, fish or a POSIX shell, a word you typed without quotes stays without them when the
  word holds only ASCII letters, digits and `_ . / - + @ :`, which these shells read as
  themselves, is not digits alone (`2024>out` would be a redirection), and ends at the end of
  the line or before a blank, `;`, `&`, `|` or `)` (with fish not `&`). With bash and POSIX
  shells it must also hold a `/`, since an alias could take a bare word without one: `./comp`
  becomes `./compress_videos.py` and `~/no` becomes `~/notes.txt`, while `comp` becomes
  `'compress_videos.py'`. Any other name, a word you typed with quotes or a backslash, and
  every word for zsh (whose global aliases can take any word) or a shell Twin does not know,
  is quoted for your shell (`'it'\''s'`). A name
  that starts with `-` completes as `./-name` unless you typed the `-` yourself, so an empty
  word (`''`) never becomes an option. With several, the word grows to what they have in
  common; when there is nothing to add, the line says how many match, and a second Tab puts
  the first of them in the line and lists them after it, the one in the line highlighted
  (`+N more` when they do not all fit, `…` before when the list has moved on). Each further
  Tab puts the next match in the line, Shift+Tab the previous one, round the ends; any other
  key leaves the match in the line and stops going through them (Enter runs the line). Hidden
  names match only when what you typed of the name
  starts with a `.`. Names your shell cannot be given on a command line (a name with a newline
  or a byte that is not text, for `sh`, `dash` or `ksh`) are left out, and the list counts
  them. Twin reads at most 2000 entries of a folder: a larger one is not completed from, and
  the line says so. Inside backquotes, or after a word Twin cannot read for sure (an expansion such as
  `$HOME`, a glob or `~user`), Tab completes nothing and switches nothing; the line says why. Only
  local folders are read; the folder is read in the background, and a result that comes
  after you typed on is dropped.
- A plain `cd` cannot change Twin's folder from inside a shell, so Twin moves the pane instead:
  `cd` and `cd ~` go home, `cd ~/dir` below it, `cd -` goes Back (Alt+Left), and `cd PATH` to an
  absolute path or one relative to the pane (quoted, or with backslashes, as a shell reads them).
  `CDPATH` is never used. A `cd` with anything more (`$`, `;`, `&&`, a glob, `~user`, an option, a
  second word, `+N`, `-N`, a quoted or escaped `~` such as `'~'` or `~"/a"`, a quoted or
  escaped `cd` or `--`) runs in the shell as typed, and so changes nothing in Twin. On the
  trash or search results only an absolute path or `~` works.

#### Inserting names

Alt+Enter and the insert menu (Ctrl+X) type names and folders at the line's cursor, quoted for
your shell, so the command gets each name exactly as it is, whatever it holds: spaces, quotes,
`$(...)`, a newline, bytes that are not UTF-8. With the line closed, they open it first (on the
line you left with Esc). The palette has Insert Paths, Insert Folder and Insert Other Folder too.

- Every word is quoted, even a plain one (`'notes.txt'`): zsh can expand a global alias on any
  bare word. Text goes in single quotes; for bash and zsh what cannot be shown as itself (a
  newline, a control character, bytes that are not UTF-8) is written `$'\xNN'`, for fish
  `\XNN`. sh, dash, ash and ksh have no such quoting, so a name that needs it is refused
  there, and nothing is typed: run such a command from a [user menu](#user-menu) entry with
  `%f`, which never goes through the command text. A shell Twin does not know gets plain single
  quotes, and a name with a quote or a backslash is refused. A name that starts with `-` is
  typed `./-name`, so the command does not take it for an option.
- The names are those an operation would act on: the selection, in the pane's order, or the
  entry under the cursor. `..` is never one: on it with nothing selected, nothing is typed and
  the line says so. A selection that changed on disk is refused, as Copy refuses it, and
  selected entries hidden by the filter or the hidden-files toggle are left out, and the line
  says so.
- A name is typed where the shell reads a new word only: not inside a quote you opened, right
  after a `\` or a `$`, inside backquotes, or inside a word, which it would split (the line
  says why). A space goes before it unless the cursor is at the start, after a space, or right
  after an unquoted `=` or `:`, where the name joins on as a value: `X=` then Ctrl+X `T` gives
  `X='/path/to/file'`, `--file=` an option's value. A space goes after it when text follows.
  Several names are separated by spaces, and the cursor ends after what was typed.
- A paste while the insert menu is open closes it and goes into the line. A key the line edits
  with (Ctrl+U, Ctrl+W, Ctrl+A...) or uses (Enter, Esc, Tab, Ctrl+Up, Ctrl+Down) stays the
  line's there, even when `[keys]` gives it to an insert action; outside the line that key
  runs the action.
- Names are relative to the active pane's folder, where the line runs. On the trash and on
  search results, where the line runs in the folder the pane came from, the names are full
  paths: a trashed file has another name in the trash, and a result's path is below the folder
  searched. `p` and `P` there give the folder the pane came from. On any other source nothing
  is typed.
- Why nothing was typed shows after the line until the next key; a name the shell cannot be
  given is also written to the log (Alt+L), in full.

The lines you run go into the history: `$XDG_STATE_HOME/twin/history` (or
`~/.local/state/twin/history`), one per line, readable by you alone. `[shell] history_size` lines
are kept (1000 by default; 0 keeps no file, and the session's lines are still there to go back
to). A line that starts with a space is run but never kept, and one equal to the line before it
is kept once. Two Twins add to the same file without losing each other's lines. A file Twin
cannot read, or that is not a history file (a symlink, another owner), is left alone: Twin says
so once and keeps the session's lines in memory only. The palette's Command History lists the
lines, newest first, for a terminal that does not send Ctrl+Up: Enter puts one on the command
line, to edit or run, and the line you had typed is still there past the newest (Ctrl+Down).

### User menu

F2 opens a menu of shell commands from the `[[menu]]` entries of the config (see
[Menu entries](#menu-entries)), in place of the active pane. Only the entries that apply to the
entry under the cursor or the selection are listed, as they were when the menu opened. The panel
says what they act on (a name, or `3 selected`).

| Key | Does |
| --- | --- |
| Up, Down, Home, End, PgUp, PgDn | move the cursor |
| Enter | run the entry under the cursor |
| an entry's `key` | run that entry at once |
| Esc, F2 | close the menu |

The command runs as `/bin/sh -c` in the active pane's folder, in Twin's terminal, with Twin
suspended meanwhile and without `CDPATH` in its environment; its `PATH` keeps only the
absolute entries (an empty entry or `.` would be the folder the pane shows). Both panes are read again when it
ends. It needs the active pane to be on the local filesystem, and `%D` the other pane too. Right
before it runs, Twin checks that the folder, the other pane's when the command has `%D`, and the
files it is given are still the ones that were listed, and refuses otherwise.

With `pause = true` (the default) the output stays on the screen and Twin waits for Enter,
saying `Press Enter to return to Twin`, or `Exit status N. Press Enter to return to Twin` when
the command failed. Ctrl+C stops the command but not the wait, so its output stays on the screen
until Enter. A failure is then written to the error log without a toast, since you have
seen it. With `pause = false` Twin returns at once and a failure is reported as a toast, as for
the editor.

#### Placeholders

| Placeholder | Stands for |
| --- | --- |
| `%f` | the name of the file or folder under the cursor, as `./name` |
| `%F` | its absolute path |
| `%s` | the names of the selected entries as `./name`, or of the entry under the cursor |
| `%S` | the absolute paths of the same |
| `%d` | the active pane's folder |
| `%D` | the other pane's folder |
| `%%` | a percent sign |

Any other `%` is an error. Names get `./` in front so that a program never takes `-rf` for an
option, `host:path` for a remote file, or a name for something in `$CDPATH` or `$PATH`.
Hidden or filtered entries that are selected are not given to `%s` and `%S`; Twin says how many
were left out. `..` is never a file or a target. `%s` with too many names for one command is
refused with "select fewer".

A name never becomes part of the command text. Each placeholder is replaced by references to
the shell's positional parameters (`"${1}" "${2}"` ...) and the values go to `sh` as arguments of
their own. So a file called `$(touch pwned)` is only the value of a parameter, which the shell
expands once and does not read as code. For that to hold, write a placeholder bare: not inside
quotes, `${...}`, a comment, or right after a `\` or a `$`. Twin refuses a command that does
otherwise.

```toml
[[menu]]
title = "Archive"
key = "a"
command = "tar czf %D/archive.tar.gz %s"     # the selection, into the other pane's folder
confirm = true

[[menu]]
title = "Convert"
key = "c"
command = "myscript %s"
when = "*.png"
```

#### Staying safe with names

The names reach the command as values, but the command can still turn a value into code if it
asks to. Keep these rules:

- Keep every variable that holds a name quoted: `"$f"`, in loops too (`for f in %s; do rm "$f"; done`
  is fine, `for f in %s; do rm $f; done` is not).
- Never use such a variable inside `${...}`, in arithmetic or as an indirection (`${!x}`).
- Never hand one to `sh -c`, `ssh`, `watch` or `xargs` without `-0`, nor put it in a
  here-document that a shell reads.
- For anything more than a line, write a script that takes its names as `"$@"` and call it as
  `myscript %s`.

As defence in depth, a command that has a placeholder is refused when it has: a backslash before a
newline, `((`, `$[`, `[[`, `${!`, a `@P}` prompt expansion, a `$'...'` or `$"..."` quote (a `$`
that ends a pattern, as in `grep 'foo$' %f`, is fine), a here-document (`<<`, whose body would
show `"${1}"` as text when its word is quoted) or a here-string (`<<<`), `printf`, `test` or `[`
with `-v`, an assignment of a placeholder (`X=%f`, `env X=%f`), a `[` earlier in the
placeholder's word, or any of the words `eval`, `trap`, `alias`, `let`, `declare`, `typeset`,
`local`, `readonly`, `export`, `read`, `unset` and `compgen`, also inside backquotes. These words
are refused anywhere in the command, even as a plain argument: `mv %s export` is refused too,
the price of not telling a command from its arguments. The error suggests a script. This list is
not the protection (the argument passing is), and it cannot catch everything.

### Plugins

A plugin is a program of yours that Twin runs on what the panes show, as an action of its own.
Each `[[plugin]]` entry of the config (see [Plugin entries](#plugin-entries)) becomes the action
`plugin.NAME`: it is in the command palette and on the help screen under "Plugins", and runs from
a key only when `[keys]` gives it one: `"plugin.wordcount" = ["alt+g"]`, in quotes, since TOML
reads `plugin.wordcount` without them as a table `plugin`. Twin never looks for
plugins anywhere else: no plugin folder, nothing from a folder you browse.

The plugin runs as a job (`plugin` in the job strip): Twin goes on, and Alt+J cancels it. Twin
writes a JSON request to its standard input, describing the panes, and reads a JSON reply from
its standard output, which may show a notice, report an error and move the panes: put a cursor
on an entry, select entries, go to a folder, read a folder again. Twin never changes a file
because a plugin said so; what the plugin itself does is up to the plugin, as for any program you
run. A plugin with `terminal = true` runs in Twin's terminal instead, so it can ask you something
(see [Terminal plugins](#terminal-plugins)).

How it runs:

- `program` is the argv, with no shell: `["/usr/local/bin/wc-plugin", "--json"]`. The first word
  is an absolute path or a name looked up in `$PATH` when the plugin runs. Twin follows symlinks to
  the file and refuses it unless it is a regular file with an execute bit, owned by you or root,
  and writable by neither its group nor others. The file checked is the file run: Twin opens it
  first and runs it through that descriptor (`/proc/self/fd/3`), so a program put at its path in
  between never runs. A script's `$0` is therefore `/proc/self/fd/3`; a binary's `argv[0]` is the
  program as written. Fd 3 stays open in the plugin (read-only, no data); ignore it.
- It runs in the active pane's folder, when it is local and still the one listed. On the trash,
  search results, an archive or an SFTP folder it runs in the local folder the pane came from
  (else your home).
- Its environment is Twin's, without `CDPATH` and `OLDPWD`, with `PWD` set to its folder and
  `TWIN_PLUGIN_API=1`, the version of the request and reply. `PATH` keeps only its absolute
  entries, as for the user menu and the shell: an empty entry or `.` would be the folder the
  plugin runs in, so a `python3` left in a folder you browse would run for `#!/usr/bin/env
  python3`.
- It is killed (its whole process group) after `timeout` seconds (10 by default, at most 120),
  when you cancel it, or when it writes more than 1 MiB to its standard output. When it exits,
  whatever it left running in its process group is killed too. A program it started in a group
  of its own (`setsid`) is not, and if that program keeps the plugin's output open, Twin stops
  waiting after half a second and reports it. A plugin may not dump core and has as many CPU
  seconds as its timeout.
- An exit status other than 0, a reply that is not one, or a timeout is an error; the last lines
  of its standard error (Twin keeps its last 64 KiB) go to the error log with it.
- Right before it starts, Twin checks that every entry the request names on a local pane is still
  the one listed, and refuses otherwise ("changed since it was listed"). It refuses a selection
  that changed on disk, in either pane, and a name or path that is not UTF-8, which JSON cannot
  carry as it is.

#### The request

```json
{
  "version": 1,
  "plugin": "wordcount",
  "twin_version": "v1.0.0",
  "active": {
    "source": "local",
    "folder": "/home/me/notes",
    "folder_location": null,
    "real_dir": "/data/notes",
    "cursor": {"name": "todo.md", "path": "/home/me/notes/todo.md", "location": null,
               "is_dir": false, "is_symlink": false, "size": 812, "mode": "0644",
               "mtime": "2026-12-01T09:30:00Z"},
    "selected": [],
    "targets": [
      {"name": "todo.md", "path": "/home/me/notes/todo.md", "location": null,
       "is_dir": false, "is_symlink": false, "size": 812, "mode": "0644",
       "mtime": "2026-12-01T09:30:00Z"}
    ]
  },
  "other": {"source": "local", "folder": "/home/me", "folder_location": null, "real_dir": "/home/me",
            "cursor": null, "selected": [], "targets": []}
}
```

- `active` is the active pane, `other` the other one, or `null` when it is not sent (see
  `sources`).
- `source` is `local`, `trash`, `search` (find results), `archive` or `sftp`. No pane of another
  kind is ever sent.
- `folder` is the folder shown, when it is a path on this machine; for search results the folder
  searched. It is `null` at the top of the trash, and on an archive or SFTP pane, which have
  `folder_location` instead (else `null`).
- `real_dir` is the folder with its symlinks resolved, for a local pane only, read from the folder
  as it is opened when the plugin starts (and only while it is still the folder listed); `""`
  otherwise.
- `cursor` is the entry under the cursor, `null` on `..` or in an empty folder.
- `selected` is the selected entries the pane shows, maybe none. `targets` is what Twin's own
  operations would act on: the selection, or the entry under the cursor when nothing is selected
  (`[]` on `..`). Selected entries the pane hides are in neither, and Twin says so.
- An entry has `name`, `path`, `location`, `is_dir` (for a symlink: whether it points at a
  folder), `is_symlink`, `size` in bytes, `mode` (the permission bits in octal, with setuid,
  setgid and sticky: `"4755"`) and `mtime` (RFC 3339, UTC; `""` when unknown). Size, mode and
  time are the entry's own (`lstat`'s): a symlink's are the link's, a folder's size is what the
  filesystem gives.
- `path` is a path on this machine, for a pane on the local filesystem, the trash or search
  results; `location` is then `null`. Anything else has `path` `null` and a `location`, whose
  parts are separate fields, never one string to take apart:
  - on an SFTP server, `{"source": "sftp", "server": {"user": "me", "host": "box", "port": 2222},
    "path": "/srv/x"}`, the server as you named it (`user` `""` and `port` `0` when ssh's own
    configuration decides);
  - in an archive, `{"source": "archive", "archive": ["/home/me/a.zip", "/inner/b.tar"],
    "member": "/docs/x.txt"}`: the outermost archive's path, then the path of each archive inside
    the one before, and the path inside the last one; with `"server"` as above when the outermost
    archive is on an SFTP server.

  Only a plugin with `sources = "any"` is sent such panes.
- Twin may add fields to the request in a later version; ignore those you do not know.

#### The reply

```json
{"version": 1, "notice": "812 words", "error": ""}
```

- `version` is required and must be `1`.
- `notice` is shown in the status bar, after the plugin's title.
- `error` is reported as an error: the toast and the error log, a line each (at most 20 lines,
  500 characters each).
- Twin ignores the fields it does not know, so later versions can add some. Nothing at all on
  standard output is fine too: no reply, nothing shown. Anything else (not JSON, two objects, no
  version) is an error. Every text is shown with control characters made visible.

The reply may also move the panes. These fields are part of version 1, and all optional:

```json
{
  "version": 1,
  "focus": {"pane": "active", "name": "todo.md"},
  "select": {"pane": "other", "names": ["a.txt", "b.txt"], "mode": "set"},
  "goto": {"pane": "other", "path": "/home/me/notes", "name": "todo.md"},
  "reload": "both"
}
```

- `focus` puts the pane's cursor on the entry `name`.
- `select` selects the entries `names`: `"mode": "set"` (the default) makes them the selection,
  `"add"` adds them to it. A name the pane does not list, hides (a filter, hidden files) or lists
  twice (search results) is left out, and the notice counts those. A `set` that selects nothing
  where there was a selection leaves none, and Copy, Move and Delete then refuse until you move
  the cursor, as after a selection lost to a reload; an `add` to such a lost selection leaves it
  lost.
- `goto` lists the folder `path` in the pane, with the cursor on its entry `name` if given. The
  path must be absolute, and is always on the local filesystem; the pane moves only if the folder
  can be listed.
- `reload` reads the `active` pane's folder again, the `other`'s or `both`.
- `focus`, `select` and `goto` are an object or a list of them, at most one per pane. `pane` is
  `"active"` (the default) or `"other"`: the panes of the request, whichever is active now. A
  plugin moves only the panes it was sent, so `"other"` is refused when `other` was `null`. A
  `goto` leaves the folder, so `focus` and `select` for the same pane are refused with it: give
  the `goto` a `name` instead.
- A name is the entry's `name` from the request, byte for byte: no `/`, never `.` or `..`.
- Each move applies only while its pane still shows the folder of the request (the same source,
  path and folder, not one put at its path since) and is shown (not a hidden tab). Otherwise the
  move is dropped, and the error log says so.
- `focus`, `select` and `goto` apply only if you have not pressed a key, clicked, turned the wheel or
  pasted in Twin since you started the plugin: they decide what your next key acts on, or where it
  copies to. Otherwise they are dropped, and the notice and the log say why. It does not matter
  whether what you did shows, or whether you undid it. A key you hold down counts once if your
  terminal says that it repeats. A terminal plugin takes the terminal, so keys typed into it do
  not count, nor do those typed into its window when it runs from `twin-gui`.
- They are dropped too when something changed without you: a dialog came up, the pane is on its way
  to another folder, or its cursor or selection is not what it was (its entry was removed and the
  pane read again). A `goto` is held to all this for both panes, whichever it moves, until its folder
  is listed, and is dropped if that takes more than 5 seconds. The reply's own `focus` and `select`
  do not count.
- A `reload`, which keeps the folder, applies whatever you did, but not to a pane on its way to
  another folder.
- For half a second after a plugin finished moving a cursor, a selection or a pane, Copy, Move, Trash,
  Delete, Rename, Multi-Rename, Pack, Permissions, Owner, the user menu (opening it and running
  an entry) and every plugin refuse with "A plugin just changed the panes; press again", so a
  key you pressed at that instant does not act on what the plugin chose.
- A field Twin refuses, a wrong name or a value of the wrong JSON type alike, is reported as an
  error, and the other fields still apply. The notice says what was selected.
- These move the panes and nothing else. Twin's own operations still check every entry again
  right before they act on it.

#### Example plugins

A shell plugin that counts the words of the file under the cursor (it needs `jq`):

```sh
#!/bin/sh
# wc-plugin: a Twin plugin. Reads the request on stdin, replies on stdout.
path=$(jq -r '.active.cursor.path // empty')   # null off the local filesystem
[ -n "$path" ] || { printf '{"version":1,"error":"no file under the cursor"}'; exit 0; }
words=$(wc -w < "$path") || exit 1
jq -n --arg n "$words words in ${path##*/}" '{version: 1, notice: $n}'
```

The same in Python, for every selected entry:

```python
#!/usr/bin/env python3
import json, sys

req = json.load(sys.stdin)
total = 0
for entry in req["active"]["targets"]:
    if entry["path"] and not entry["is_dir"]:
        with open(entry["path"], encoding="utf-8", errors="replace") as f:
            total += len(f.read().split())
json.dump({"version": 1, "notice": f"{total} words"}, sys.stdout)
```

```toml
[[plugin]]
name = "wordcount"
title = "Word Count"
help = "Count the words of the selected files"
program = ["/home/me/bin/wc-plugin.py"]
when = "selection"

[keys]
"plugin.wordcount" = ["alt+g"]
```

Make the script `chmod 755` (or `700`), not writable by its group or others.

A plugin that selects, in the other pane, the files whose names the active pane's selection has
(Python):

```python
#!/usr/bin/env python3
import json, sys

req = json.load(sys.stdin)
names = [e["name"] for e in req["active"]["selected"]]
json.dump({"version": 1, "select": {"pane": "other", "names": names}}, sys.stdout)
```

#### Terminal plugins

With `terminal = true` a plugin runs in Twin's terminal, as the editor (F4) and the user menu do:
Twin steps aside until it exits, then reads both panes again. Use it for a plugin that asks you
something, such as a picker. All of the above holds, with these differences:

- Its standard input, output and error are the terminal. The request is on file descriptor 3
  (`TWIN_REQUEST_FD=3`; read-only, from the start), and the reply goes to file descriptor 4
  (`TWIN_REPLY_FD=4`), at most 1 MiB, past which the plugin is killed. The reply is the same as
  above. The program runs as `/proc/self/fd/5`, so a script's `$0` is that.
- It is not a job: no `timeout` (a terminal plugin with one is a mistake of the config), no CPU
  limit, and no cancel from the jobs panel. It runs in its own process group, which gets the
  terminal while it runs: Ctrl+C reaches the plugin, not Twin. When it exits, what it left in its
  group is killed, as for any plugin. Stopping it with Ctrl+Z does nothing: Twin lets it go on
  (a plugin stopped more than 10 times is killed).
- The panes are read again afterwards, and `focus` and `select` apply to those listings, so they
  find the files the plugin made. If a program the plugin started outside its process group keeps
  fd 4 open, Twin stops waiting after half a second, reports it, and applies none of the reply.
- If a pane the moves need (its own; for a `goto`, both) is still loading 5 seconds later, a server
  that does not answer say, none of the moves apply, and the notice and the log say so.
- From Twin's window (`twin-gui`) the plugin runs in your terminal emulator
  ([`[gui] terminal`](#configuration)), in a window of its own, with the same descriptors, folder and
  request, and you can go on using Twin meanwhile. If an entry or a folder the request names changed
  while the terminal opened, nothing is run. If you do anything in Twin before it ends, the reply moves
  no pane, as above. Closing the plugin's terminal, or Twin's window, ends the
  plugin: it gets SIGHUP and is killed after 2 seconds, and none of its reply is applied.

A picker with [fzf](https://github.com/junegunn/fzf) that puts the cursor on the file you choose
(it needs `jq`):

```sh
#!/bin/sh
# pick-plugin: a terminal plugin. The request is on fd 3, the reply goes to fd 4.
dir=$(jq -r '.active.folder // empty' <&3)
[ -n "$dir" ] || exit 0
name=$(ls -A -- "$dir" | fzf) || exit 0   # Esc: no reply, nothing moves
jq -n --arg n "$name" '{version: 1, focus: {name: $n}}' >&4
```

```toml
[[plugin]]
name = "pick"
title = "Pick"
program = ["/home/me/bin/pick-plugin"]
terminal = true

[keys]
"plugin.pick" = ["alt+p"]
```

### New folder

Alt+N (F7) asks for a name in the status bar. Enter creates the folder in the active pane's
directory and puts the cursor on it; Enter with no name, or Esc, cancels. A name that is `.`,
`..` or contains a `/` is refused. A pane showing that directory in the other
side reloads too. On an [SFTP](#sftp) pane it makes the folder on the server (not undone). The name can be in any
script, and can be pasted with the terminal's paste (Ctrl+Shift+V in most terminals): a line
break at the end of the paste is dropped, any other becomes a space. The usual editing keys work: ←/→, Home/End, Backspace/Delete, Ctrl+W (delete a word)
and Ctrl+U (delete to the start).

### Copy Path

Alt+P puts the full path of the target entries on the clipboard, one per line. The selection
is kept. The status bar says `Copied <path>` (the end of a long path), or `Copied N paths`; this
notice is not logged. Copy Path has no function key: F9 opens the palette.

## Views

### Previews

Alt+V (F3) shows the file or folder under the cursor in place of the active pane, with its name
in the top border; the other pane stays visible. Ctrl+Q ([quick view](#quick-view-and-info)) shows the same previews in the
inactive pane's place as the cursor moves. What a preview shows depends on what the entry is:

| Entry | Preview |
| --- | --- |
| Source code and config files (`.go`, `.py`, `.toml`, `.yaml`, `.html`, scripts with a `#!` line and the like) | The text, highlighted in the colours of the [theme](#theme) |
| JSON | Laid out with indentation when it is valid, then highlighted; invalid JSON is shown as it is |
| Markdown (`.md`, `.markdown`) | Rendered to the width of the text area: headings, lists, quotes, tables, code blocks. Images are never loaded; a link shows its text and its URL |
| Other text | The text; long lines wrap |
| A binary file | A hex dump: the offset, 16 bytes in hex (8, 4, 2 or 1 in a narrow pane) and the same bytes as ASCII, a dot for each that is not printable. F3 pages through a local file of any size |
| A folder | A tree two levels deep, then, for a local folder, how its size is shared among its entries |
| PNG, JPEG, GIF (its first frame), WebP, BMP, TIFF | A line with the format and size, and the picture under it (Kitty graphics, else half blocks) |
| PDF | The text of the first 20 pages, under the page count |
| Audio and video | The container, duration, bit rate, tags and one line per stream |
| zip (also `.jar`, `.docx`, `.epub` and other zip formats), tar, `.tar.gz`, `.tar.bz2`, `.tar.xz`, `.tar.zst`, and one file compressed with gzip, bzip2, xz or zstd | The entries in stored order, with mode, size, time and link target, under their count and total size |
| An empty file | `(empty file)` |

FIFOs, sockets and device files are never opened. A 7-Zip archive on a local file is listed by
7-Zip when it is installed (and `[preview] programs` is on), else named. Text
that is not valid UTF-8, or that holds a NUL byte, is shown as hex. Whatever the file holds,
only text and colours reach the terminal: control characters are drawn as `?`, and the colours
of a renderer are kept but nothing else it writes.

| Key in F3 | Action |
| --- | --- |
| `↑` `↓` or `k` `j` | Scroll by a line |
| `PgUp` `PgDn` | Scroll by a page |
| `Home` or `g`, `End` or `G` | Top or bottom |
| `h` or `F4` | Show the file in hex, text too, and back; the scroll position is kept. F4 does this in the viewer only; in quick view F4 stays Edit |
| `d` | Show the git diff of a changed file in place of its content, and back |
| `r` | Show the raw text, without highlighting, laid-out JSON or rendering, and back |
| `w` | Cut long lines at the edge instead of wrapping them, and back |
| `Esc` or `q` | Close |

The bottom line of the viewer shows the keys that apply to the file in front of you: `r` and `w`
only for text, `d` only for a file git reports changed, and `h` not for a folder or an empty
file. The same keys work in quick view while the panel has the keyboard (Tab), and the bottom
line then shows them for the file in the panel, with `Esc` as Back. The help screen lists them
too.

Text shows at once, and highlighting or rendering follows a moment later, so a large file never
holds up the screen. When a file is not highlighted or rendered, the preview says why in a line
over it:

- `Not highlighted: too large`: a JSON file is read up to 1 MiB and laid out up to 64 levels,
  but its laid-out text must still be within 512 KiB to be highlighted. Of a file longer than
  that (JSON over 1 MiB included), the first 512 KiB up to the end of a line are shown and
  highlighted, under a line that says how much; a comment or a string the cut leaves open is
  coloured to the end.
- `Not highlighted: a line is too long`: a line of more than 10,000 characters, as minified code
  has.
- `Not highlighted: too slow`: highlighting got its time, one second in quick view and three in
  the viewer.
- `Not rendered: too large`, `Not rendered: too complex`, `Not rendered: too slow`: a Markdown
  file over 64 KiB, one nested very deep or with thousands of headings, or one that took longer
  than that time to render. The source is shown highlighted under the line, as other source
  is: the first 512 KiB of a larger file, and plain when a line is too long.

A preview that stops for time is not remembered, so it is tried again the next time. Whatever
the file, no preview is longer than 4 MiB of text: past that a line says the rest is cut. Other
text is read up to the first 100 KB, and a line says so when a file is larger. Previews are remembered while the file is unchanged (up to 32 MiB), so a file looked at
in the viewer shows at once in quick view; a file that changed on disk is read again, and F3
always reads again.

**Hex.** The viewer's hex view reopens the file for each page and refuses a file that is no
longer the one it read. If the file shrank, it shows what is left and says where the file ends
now. Quick view shows the first 16 KiB.

**Git diff.** `d` shows the changes of a file git reports as modified, staged or both: the work
tree against the index, the index against `HEAD`, or both, as the file's status says. It works
on the local filesystem only, and a clean file, an untracked one or a file outside a repository
says why there is no diff. Twin runs only git's plumbing commands (`diff-files`,
`diff-index`), which never write the index, with the repository's external diffs, text
conversion, filters and hooks switched off. The diff stops at 256 KiB, and a file or a blob
over 32 MiB is not diffed. Quick view shows the file's content, and `d` its diff.

**Folders.** The tree reads the folder through the pane's source, in the pane's order and with
hidden entries, and shows at most 300 entries: those of the folder first, and the rest of the
room shared among its subfolders. A symlink to a folder is shown as a link and never listed.
`… N more` counts what is left out. For a local folder the breakdown that follows is a count of
sizes with bars, made by a read-only walk like the one behind [Space](#folder-sizes): by
descriptor, a symlink counts as itself and is never followed, another mount is not entered (its
entry is marked, not counted), and a hard link counts once. The walk stops after 2 seconds or
200,000 entries; the sizes it got then are shown with `≥` and the entries it did not reach are
marked as not counted. A folder whose size Space already counted for the pane is not walked
again. `..` shows the tree only. A folder preview is never remembered, as a change two levels
down leaves the folder's time as it was.

**Images.** In half blocks a picture is drawn two pixels to a cell, scaled to the text area with its shape
kept and centred; transparent parts show the terminal's background. A file over 64 MiB, a
picture over 40 million pixels or one that would take more than 256 MiB to decode is refused
with a line saying so, before it is decoded. A damaged file or an animated WebP gets a line, not
a picture. A terminal without colour, one in the ASCII mode and `[preview] images = "none"` show
the line alone. GIF shows its first frame; nothing is animated.

On kitty and Ghostty, with true colour or 256 colours, the picture is drawn with the Kitty
graphics protocol, at the terminal's own resolution and scaled to the text area's pixels; a
dialog or a scroll over it works as over any text. Twin deletes a picture from the terminal when
it leaves the screen and all of them when it quits. On 16 colours, and on other terminals
(WezTerm, Konsole and the like), pictures are drawn in half blocks. Under tmux the protocol goes
through tmux's passthrough, which needs `set -g allow-passthrough on` in `tmux.conf`; without
it, set `images = "halfblocks"`. Forcing `images = "kitty"` on a terminal that does not know the
protocol can show the picture's base64 as text or in a window title.

**PDF, audio and video.** These are read by other programs: `pdftotext` and `pdfinfo` (from
poppler) for a PDF, and `ffprobe` (from FFmpeg, version 6.0 or later) for audio and video.
Without a program a note says what is missing and the preview is tried again the next time. They
run only on local files, and the file is handed to the program as an open descriptor, never as a
path, so a program cannot be made to open anything else; `ffprobe` may open nothing but that
descriptor, so a playlist that names other files or addresses is not followed. A program runs
with no shell, an empty environment, resource limits and its own process group, and is killed
after 3 seconds, when its output passes 1 MiB, or when you move on. `[preview] programs = false`
never runs one.

**Archives.** An archive is listed, never unpacked to disk and, but for a 7z, never opened by another
program. A zip is
read by its central directory only, so a zip bomb costs what its directory costs. A tar is read
as a stream; a compressed tar is unpacked on the way up to 256 MiB or 2 seconds, and what was
read by then is shown. At most 5,000 entries are listed, and the rest is counted. An entry whose
name or link target is absolute or has a `..` part is marked `(unsafe path)`; link targets are
shown and never followed. A damaged archive shows what could be read before the damage, with a
note.

### Quick view and info

Ctrl+Q (Quick View) and Ctrl+L (Info) show a panel in place of the inactive pane. It follows the
active pane's cursor: move the cursor and the panel shows the new entry, a moment after the
cursor stops, so holding a key down reads only where it ends. The same key again shows the pane
again; the other key switches the panel to the other mode.

Quick view shows the entry under the cursor as the [previews](#previews) describe. A file that is
not text shows hex, an empty file says so, and a folder shows its tree and sizes. FIFOs, sockets
and device files are never opened.

Info shows the name, path, type, size (with the exact bytes), mode (as `ls` writes it and in
octal), owner and group with their ids, the modified, accessed, changed and born times, the
device, inode and link count, the target of a symlink (or why it could not be read), the mount
point and filesystem type, the MIME type of a file and its git status. A folder's size is the one
[Space](#folder-sizes) counted, and for a local folder says how to count it until then. For a trashed item it shows
where it came from and when it was deleted. On a source other than the local filesystem it shows
only what the listing has.

Tab moves the keyboard to the panel, so that the arrows, PgUp, PgDn, Home and End scroll it;
Esc or Tab gives it back. While the panel has the keyboard, the status line shows the keys it
takes (in quick view the [viewer's keys](#previews) that apply to the file shown) and `[Esc]
Back`. The viewer's letters `h`, `d`, `r` and `w` stay the panel's even where they do not
apply (in info, or `h` on a file with no hex view): then they do nothing, never the action a
[key preset](#key-presets) gives them (vim's `h` Parent, `d` Trash (Ask), `r` Rename). Any
other key runs its action on the active pane as usual, so vim's `j` and `k` move the hidden
cursor of the active pane (the quick view follows it) rather than scroll. Copy and
Move still go to the directory of the hidden pane, which the panel's bottom border shows as
`→ dir`. The hidden pane stays as it was and stays live: it is watched and reloaded, and its
tabs and selection are kept. If a read hangs on a stuck mount, it holds a background goroutine,
but Twin stays responsive.

### Directory history

Each pane remembers the directories it has been in. Alt+Left or Alt+Y goes back to the one
before, Alt+Right or Alt+U forward again after a Back. Going somewhere new after a Back drops
the part that was ahead. The cursor returns to the entry it was on in that directory. A
directory that is gone is skipped with a notice and removed from the history. A pane keeps 100
entries, for this session only: the history is not saved. The trash and other places that are
not the local filesystem are not recorded.

Alt+H opens the active pane's history in place of the pane, newest first; `•` marks where the
pane is now. Enter goes to the entry under the cursor without changing the history, so Back and
Forward still walk the same list. Esc or Alt+H closes it.

### Favorites and drives

Alt+F or Ctrl+\ opens a list in place of the active pane: the favorites first (at first, your
home directory and whichever of Documents, Downloads, Desktop, Pictures, Music and Videos exist
in it), then `Trash` (see [Trash browser](#trash-browser)), then the drives mounted under
`/media`, `/mnt` and `/run/media`, then a Recent section: up to 8 directories, ranked by
frecency, which combines how often and how lately a directory was visited, with older visits
counting less (as in zoxide). Favorites are left out of it. Twin starting in a directory is not
a visit. The list keeps its order while it is open.

| Key | Action |
| --- | --- |
| `↑` `↓` or `k` `j`, `Home` `End` | Move |
| `Enter` | Open in the active pane |
| `d` or `Delete` | On a favorite: remove it from the list. On a drive: unmount it (with `udisksctl`, else `umount`; not while a job works on it). Both ask `y`/`n` in the status bar first, with the list still showing; `n` or Esc returns to the list. On a Recent entry: forget it, without asking |
| `Esc`, `q`, `Alt+F` or `Ctrl+\` | Close |

A forgotten directory stays out of Recent, also against saves from another Twin, until you visit
it again.

Alt+A adds the directory under the cursor to the favorites, or the active pane's own directory
when the cursor is on a file or on `..`; a directory already in the list is not added again.
Favorites are saved as soon as they change (see [State](#state)). The drive list is read when
Twin starts, each time the list opens and after each unmount.

### Drive picker

Alt+F1 opens the drive picker for the left pane and Alt+F2 for the right one, as in Midnight
Commander; the pane becomes the active one and the picker takes its place. Desktops often keep
Alt+F1 and Alt+F2 for themselves: the palette has both as Left Drives and Right Drives. The
picker lists the drives `lsblk` finds, grouped by disk (name, model, size, transport), each
filesystem with its label (or device name), size, type and mount point, or `not mounted`. A
removable or USB drive is marked `⏏`, a drive with a system mount (`/`, `/boot`, `/home`, swap,
or the one your home is on) `⌂` (`^` and `#` on a terminal without Unicode). Below them come the
hosts of `~/.ssh/config`, with their user, host name and port when the config sets them. The
drives and the hosts are read again each time the picker opens.

| Key | Action |
| --- | --- |
| `↑` `↓`, `PgUp` `PgDn`, `Home` `End` | Move |
| `Enter` | On a mounted filesystem: go there. On one that is not mounted: mount it with `udisksctl`, then go there. On a host: connect the pane to it over [SFTP](#sftp), on your remote home |
| `u` | Unmount the filesystem, without asking |
| `p` | Power off the filesystem's disk, after a `y`/`n` question that names it; its mounted filesystems are unmounted first |
| `r` | Read the drives and hosts again |
| `Esc`, or the key that opened it | Close; the other pane's key moves the picker to that pane |

Twin never unmounts or powers off a system drive, a disk that is not removable or on USB, a disk
that shares a filesystem with another one (btrfs, RAID or LVM spanning disks), or a drive a job
is working on: the picker says why under the list instead (for a job, in the status bar). Before acting, Twin lists the drives
again and refuses a device that is no longer the one listed. When polkit does not let
`udisksctl` act without a password, Twin asks whether to run the command in the terminal, where
polkit can ask for it. Without `lsblk` the picker lists the drives mounted under `/media`, `/mnt`
and `/run/media` instead, which Enter opens and `u` unmounts.

### Find files

Alt+F7 (or Alt+/) opens a dialog in place of the active pane that looks for files below the
pane's folder. Tab and Down go to the next row, Shift+Tab and Up to the previous one, Space
ticks a box, Enter starts the search and Esc closes the dialog. It starts filled with what the
last search looked for.

- **Name**: part of a name, or a glob when it has `*`, `?` or `[`. Case does not matter unless
  "Name: match case" is ticked; "Name is a regular expression" reads it as one instead. Empty
  matches every name.
- **Content**: text to find inside files, plain or, with "Content is a regular expression", a
  regular expression; "Content: match case" makes it case sensitive. It is matched a line at a
  time, and a binary file (a NUL byte in its first 8 KiB) never matches. Empty skips the
  content.
- **Depth**: how many levels below the folder to look, 1 or more; empty is any.
- **Hidden files and folders**: off by default. Everything in a hidden folder is hidden too.
- **Stay on this filesystem**: on by default; a folder on another mount (a drive, a bind
  mount, a subvolume) is not entered.

Twin runs `fd` (or `fdfind`) for names and `rg` for content when they are installed, and
otherwise walks the tree itself; the results are the same. Symlinks are never followed: a
link is a result by its own name, never a folder to go into, nor a file whose content is read.
Ignore files such as `.gitignore` are not honoured: a find finds everything. What `fd` and `rg`
print is checked again by Twin (a path below the folder, a name that matches, nothing hidden
unless asked for, no folder reached through a symlink, no other mount when staying on one
filesystem), and anything else is dropped. A search stops at 50 000 results.

**The results panel.** The results appear in the pane while the search goes on, each as its
path below the folder searched, and the header reads `folder: find <what>`. The footer shows
the progress: the folders searched and the results so far, and at the end how it ended
(`stopped`, or `stopped at the limit`). The filter, quick search, Select Group and the
hidden-files toggle work on the path shown. Enter on a result goes to the file: its folder opens
in the pane with the cursor on it, and the results are gone (a search still running stops).
Esc stops a running search; Esc again, Backspace, or Enter on `..` leave the panel and return
to the folder it was opened from. Every listing looks at each result afresh and drops those
that are gone, and one whose folder is another folder now (or is reached through a symlink) is
dropped with a note in the error log.

A results panel keeps searching as long as any tab holds it. Its tab is labelled
`<folder>: find <pattern>`. Results tabs are not saved: after a restart the tab opens on the
folder.

What works on results:

- View (F3), Edit (F4), Quick view, Info, Copy Path and Compare.
- Copy (F5) to a local folder in the other pane. Two results with the same name in one batch
  are refused, since both would go to one place. Links are copied as links.
- Trash (F8), as one job with one Ctrl+Z. Each result is trashed as a local pane on its folder
  would; a folder result together with results inside it trashes the folder only. "Delete for
  good?" is asked only for results whose filesystem has no trash, which it lists by path.
- Open in Other on a found folder.

Refused: Move, Rename, Multi-rename, Delete for good (directly), New folder, New file,
Permissions, Owner, Symlink and Hard Link, Synchronize Directories, folder sizes, and using the
panel as the destination of a copy.

View and Edit act only if the result's folder is still the folder it was found in and the file
is unchanged; otherwise they say so and you search again. Viewing a result that is a symlink is
refused (Enter goes to it).

### SFTP

**SFTP Connect** (Alt+S, or the palette), or Enter on a host of the drive picker
(Alt+F1, Alt+F2: the hosts of your `~/.ssh/config`, connected by the name written there), shows
a remote folder in the active pane. In the Connect dialog, type
`[user@]host[:port][/path]`: `box`, `me@box:2222/srv/www`, `box:/srv` or `box:docs` (relative
to your remote home), an address in brackets (`[::1]:22/tmp`). Without a path the pane opens
on your remote home. The line under the field says what Enter connects to, or why it cannot.

Under the field the dialog lists the recent targets, newest first, then the hosts of
`~/.ssh/config` with their user, host name and port when the config sets them, both narrowed
down by a fuzzy match of what you type. A host is connected by its name, and ssh reads the
config for the rest.

| Key | Action |
| --- | --- |
| `↓` `↑`, `PgDn` `PgUp` | Pick an entry of the list; `↑` from the first goes back to the field, and so does typing |
| `Enter`, or a double click | Connect what is typed, or the entry picked. The dialog says `Connecting to …` and closes once the pane is connected; a failure is shown in the dialog (and kept in the error log). Esc meanwhile closes the dialog, and the pane still goes there |
| `Ctrl+T` | Log in in the terminal first (as `Log in in the terminal?` below does), for a host that asks for a password, a passphrase or a host key |
| `Tab` | Put the entry picked in the field, to add a path; else complete the host name typed from `~/.ssh/config`'s hosts |
| `Delete` | On a recent target: forget it (in the field it deletes, as usual) |
| `Esc`, or Alt+S | Close |

A paste of more than one line, or of characters that cannot be shown, is refused, and the
dialog says so. The last 10 targets connected (from the dialog, the drive picker or a reconnect) are kept in
[`state.json`](#state): host, user, port and the folder the pane opened on, never a password. The header shows the host before the path, the remote home as `~`
(`box:~/docs`), and the free space when the server reports it. Esc, Backspace or `..` at `/`
come back to the local folder the pane was on.

Twin speaks SFTP through your `ssh` program (`[ssh] program`), never with a login of its own:
ssh reads your `~/.ssh/config`, your agent and keys, and `known_hosts`, so a host alias, a
`ProxyJump` or a `User` there work as in a terminal. It runs ssh with `BatchMode=yes`, so ssh
never prompts while Twin draws the screen. When it needs to ask (a password, a passphrase, a
host key it does not know or that changed, a security key), Twin asks `Log in in the terminal?`;
`y` runs ssh in the terminal (Twin is suspended, as for the editor), where OpenSSH asks you
itself and then stays in the background as a control master, and the pane connects through it.

On a remote pane you can browse, view files (F3, quick view; text and hex, as for a file that is
not local, and a remote document is never cached), copy files and folders out to a local pane
(F5) and into the server from a local pane (F5), make folders (F7), rename an entry (Shift+F6)
and delete (Shift+F8). Symlinks are copied as links both ways, and a file is copied out only if
it reads to the size the server listed. Copy Path copies the remote path as text. Moving either
way (copy, then delete what you no longer need), the trash, Multi-Rename, permissions, owners,
links, new files, packing into the server, editing, opening with a program, the user menu, the
shell and the command line refuse a remote pane.

Writing on a server is weaker than on the local disk, and Twin says how:

- **By path.** SFTP has no folder handles, so every request names a whole path, which the server
  resolves again each time. Twin has the server resolve the folder it works in first (its real
  path, without symlinks), and right before it makes, renames, changes or removes anything in a
  folder, or lists one to delete it, it looks at that folder again: still a folder and not a
  symlink, of the mode and owner it had, and still reached without a symlink. A folder that
  fails this is stopped there, with "changed since it was listed". An entry counts as unchanged
  when it has the type, permissions, owner, size and modification time (to the second) it was
  listed with (a folder's size and time are not compared). What is
  left: remote entries have no identity, and another user of the server who swaps something in
  the instant between the last look and the request still wins; with a little timing on the
  server that instant is easy to hit.
- **Safe paths.** So Twin follows OpenSSH's own rule for its key files: a folder is on a *safe
  path* when every folder from `/` down to it is owned by you or root and writable by no one
  else, a sticky folder such as `/tmp` excepted (others can add entries there but not rename
  yours). Twin learns which user you are from an empty file it makes and removes again (in your
  remote home, or else the folder it acts in), never from who owns the home, which can be someone
  else's folder. Where the path is not safe, other users could redirect what Twin does to files
  outside what you chose, so Twin does not delete, rename or copy into anything there: it says
  `other users can change folders on HOST:PATH; Twin does not delete there: do it in a shell on
  the server` (or rename, copy), before asking anything. When it cannot tell who you are, it
  says so and refuses the same. On a safe path a delete still never goes into a folder that
  someone else owns or others may write to ("left: other users can change it"), and a copy
  never merges into one. New folders are not refused. The rule cannot guard against root, or
  against yourself in another session.
- **The folder you see is the folder Twin acts in.** A pane on a server lists the real folder
  its path leads to (symlinks resolved), under the path you went to, and remembers it. A
  delete, a rename or a copy into it goes ahead only while the path still leads to that folder;
  if it leads elsewhere now (someone replaced a folder on the way with a symlink), Twin says
  `changed since it was listed: it leads to another folder now; Ctrl+R lists it again`. If the
  path led elsewhere by the time the listing was done, the listing says it changed while it was
  listed, and Twin acts there only after Ctrl+R (`could not tell which folder this is`). The
  path as you see it must be safe too: every symlink on it is followed by Twin itself, and none
  may be someone else's in a folder others can write to (such as `/tmp`), nor lead through a
  folder that someone else owns or others can write to.
- **Copying in.** Each file is written to a new `.twin-up-*` name in a staging folder, also
  `.twin-up-*`, that Twin makes in the destination folder, owner-only (`0700`) and checked so
  before any file goes in, and removes at the end (in a folder the copy made itself, which is
  owner-only while it is filled, the file is written there). The server creates the file with
  its own default mode, as SFTP's open carries no mode here, so the staging folder is what keeps
  others from opening it; the first request on it makes it owner-only too. Each file is then flushed to the server's disk
  when the server offers `fsync@openssh.com`, given its permission bits (never setuid, setgid or
  sticky) and time, then put in place. Its time is set by path, while the file is still open,
  and the open file is then asked whether it got it; one that did not is not put in place. A
  free name is taken with a hard link where the server offers `hardlink@openssh.com` (a link
  never replaces anything), else with a plain rename, which OpenSSH's server refuses over an
  existing name; either way a file that appears meanwhile is kept. Overwriting what you chose in
  the conflict dialog happens only while it is still what the plan saw (type, permissions, size,
  time), with `posix-rename@openssh.com`, which replaces in one step; a server without it gets no
  overwrite at all, and says so. New folders are owner-only while they are filled, and get their
  own mode and time at the end, each set right after a look at the folder. Folders you choose to
  merge are entered only while they are folders (never through a symlink). A cancelled or failed
  file leaves no `.twin-up-*` file behind, unless the connection is lost for good or its folder
  changed, which the error says; files done before stay, as for any copy, and a new folder whose
  copy did not finish is named in the error, left owner-only (`0700`). The free space is
  checked when the server reports it. Symlinks are copied as links where the server makes them,
  and skipped (and said) where it does not; devices, FIFOs and sockets are skipped; a mount point
  inside a folder is not entered; a name with a backslash is refused, as a Windows server would
  read it as a folder separator. The owner and `[copy] verify` do not apply.
- **Delete is for good.** A server has no trash: F8 (or Delete) asks `No trash on HOST: delete for
  good?`, which only Shift+Delete or Shift+F8 confirm (y, Esc, Enter do not), and Shift+F8 asks
  as for a local permanent delete, saying there is no trash. A folder is deleted from the bottom
  up, each entry from a listing made right then and looked at before it goes, its folder looked at
  again too (see By path), a symlink as a link (never what it points to); a folder stays when
  something in it could not be deleted. One delete stops after 100,000 entries, or 256 folders
  deep, and says so.
- **No undo.** Renames, new folders and copies on a server push nothing for Ctrl+Z.

Connections:

- Panes and tabs on one host share one connection; it is closed once no pane, tab or job uses
  it. Connections to one host share one login: ssh's `ControlMaster`, with its sockets in a
  folder of this Twin's own, `$XDG_RUNTIME_DIR/twin/ssh/PID`. `$XDG_RUNTIME_DIR` is used only
  when it is an absolute folder of yours that no one else may enter (mode `0700`, as systemd
  makes `/run/user/UID`), holding only letters, digits and `/._-`, and short enough for a
  socket's name (the whole folder at most 49 bytes); else the folder is `twin-UID/ssh/PID` in
  `$TMPDIR` or `/tmp`. Each level Twin makes is `0700`, and one that is not yours or is open
  to others is refused. When Twin quits, it closes every connection, asks each master to exit
  (`ssh -O exit`) and removes the folder.
- When the connection fails (a timeout, a lost link), the pane keeps the listing it showed,
  with the error, until Ctrl+R or moving in the pane connects again.
- A server that sends nothing for 30 seconds while Twin waits for an answer is disconnected,
  and so is one whose link dies (ssh's `ServerAliveInterval=15`, `ServerAliveCountMax=2`), or
  one too slow to answer at all (a request other than a read in 2 minutes, a read at less than
  16 KiB/s); a listing may take 2 minutes in all. Cancelling a copy or leaving a preview ends a
  read under way at once, closing the connection if the server is in the middle of it. The pane then says so; Ctrl+R (or moving in the pane)
  connects again. When connecting again needs a login (the background master ended), Twin asks
  `Log in in the terminal?` as at the first connect.
- The server is not trusted: entries whose names are not names (empty, `.`, `..`, with a `/`)
  and second entries of one name are left out and counted, a listing stops after 64 MiB from the
  server or 200,000 entries, and the copy out checks every name, size and link (see
  [Copy and Move](#copy-and-move)).

### Sync panes and Open in other

Alt+I opens the active pane's directory in the other pane. Alt+O opens the directory under the
cursor (including `..`) in the other pane; on a file it does nothing. The active pane stays
active.

## The window (twin-gui)

`twin-gui` is Twin in a window of its own, on Wayland or X11. It is the same program as
`twin-fm`: it runs the same code and draws Twin's screen as a grid of cells. So the panes, the
dialogs, the actions and their keys, the [plugins](#plugins) and everything else in this manual
apply to it. This chapter says what differs.

Both programs read the same [config file](#configuration) and the same [state](#state), and the
command line's history is one file for both. `twin-fm` checks the `[gui]` section and does
nothing with it.

### Starting the window

```bash
twin-gui
```

The release archives, the `.deb` and `.rpm` packages (named `twin-gui`, which does not need
`twin-fm`) and the Nix flake (`github:meirka8/twin#twin-gui`) are separate from `twin-fm`'s.
They install a desktop entry named Twin, `twin-gui.desktop`; the archive holds the file beside
the program. From source, build it in the `gui` folder:

```bash
cd gui
go build -tags prod ./cmd/twin-gui
```

Without `-tags prod`, F12 opens the inspector of the window toolkit, a developer's panel, and
Twin never gets the key.

- The options are `--version` and `--help`. There is no folder argument: any other argument is an
  error. There is no `--cwd-file` and no `--shell-init`, so the
  [`tw` function](#changing-the-shells-directory-on-exit) is for `twin-fm` only.
- The left pane starts in the directory `twin-gui` was started from, which for a start from a
  desktop entry is the launcher's choice. The right pane reopens where it was, as in `twin-fm`.
- With neither `WAYLAND_DISPLAY` nor `DISPLAY` set, it prints
  `twin-gui: no display: WAYLAND_DISPLAY and DISPLAY are not set` and exits with status 2.
- The exit status is 0 after a normal end, 1 when Twin could not start or did not close cleanly,
  and 2 for a wrong argument, no display or a failure of the window. The reason goes to standard
  error.
- It loads the system's Wayland, xkbcommon and EGL libraries when it starts, and needs glibc. The
  packages depend on them. It also needs a monospace font, such as DejaVu Sans Mono.
- The desktop knows the window as `twin-gui` (the app ID on Wayland, the window class on X11).

### Keys in the window

Keys are those of the [shortcut table](#shortcuts), with your preset and `[keys]`. The window
reads them as a terminal with the Kitty keyboard protocol sends them, so a chord such as Ctrl+M
(Multi-Rename) is not mistaken for another key.

- **Paste.** Ctrl+Shift+V and Shift+Insert paste the clipboard. The window takes both before Twin
  sees them: a `[keys]` binding on either never runs, and nothing says so. A clipboard of more
  than 256 KiB is not pasted at all, and the status bar says
  `Paste: the clipboard holds more than 256 KiB`. There is no middle-click paste.
- **Clipboard.** Copy Path puts the path on the clipboard through the window and needs no
  `wl-copy`, `xclip` or `xsel`.
- **Keys of the desktop.** A desktop or compositor keeps some keys before any window sees them.
  Commonly these are Alt+F1 and Alt+F2 (Twin's [drive pickers](#drive-picker)), Alt+F4, Alt+Tab,
  Alt+Space, Alt+F5 to Alt+F10 on GNOME and Xfce, Ctrl+F1 to Ctrl+F4 on KDE, every Super chord,
  Ctrl+Alt with a function key, Print Screen and the input method's switch keys. Free the key in
  the desktop's settings, give the action another key in `[keys]`, or use the
  [command palette](#command-palette).
- **Layouts.** On a layout with no Latin letters (Hebrew, Russian), Ctrl and Alt chords with a
  letter or a digit still work: the key counts as the letter or digit of your first Latin layout,
  else of the US keyboard. A chord with punctuation (Alt+/, Alt+.) is the key that types that
  character in the current layout, not the key at its US position. A symbol that the layout has
  under Shift reads with Shift (Alt+Shift+7 on a German keyboard). AltGr types what the layout
  says.
- **Input methods.** Dead keys, Compose and an input method work. The text an input method
  commits is typed, character by character. What you are still composing (the preedit) is not
  drawn in Twin's screen: the input method shows it in its own window, placed at the bottom left of
  Twin's window.

### The mouse in the window

The [Mouse](#mouse) section applies. Differences:

- No terminal is in between, so none takes Shift+click for its own selection.
- The window has no text selection of its own. `[view] mouse = false` makes Twin ignore the
  mouse, and nothing else uses it then.
- A middle click does not paste.
- Files can be dragged out of the window: see the next section.

### Dragging files out of the window

On Wayland, files can be dragged from a pane onto another application: a video onto a player, a
file onto a browser's attach field, files into another file manager.

Press the left button on an entry and move the pointer 8 pixels or more with the button held.
The press is a click like any other first, so the cursor goes to the entry.

- **What is dragged.** An entry that is not selected is dragged alone. A selected entry drags the
  whole selection, of the entries the pane shows; the status bar then says how many go, how many
  of them are out of view and how many are left out. One drag takes at most 1000 entries, and
  fewer when their paths are long or not in Latin letters (the list handed over is at most
  64 KiB): drag their folder instead.
- **Folders.** A folder is dragged as a folder, handed over as it is: the other application
  walks it, and follows the links inside it if it likes, wherever they lead. Twin checks the
  folder itself and does not look inside.
- **Only a plain press.** Shift+click, Ctrl+click and the right button select, as they did, and
  start no drag. A press on anything that is not an entry, or while a dialog is open, drags
  nothing and says nothing.
- **A copy only.** The other application is offered the files to copy, never to move. Twin does
  not move, remove or change a file for a drag, whatever is done with it where it is dropped, and
  it does nothing when a drag ends. A drag given up (Esc, or a drop where nothing takes it) does
  nothing, and a drop says nothing in Twin.
- **What the other application gets.** The list of the files' addresses (`file://`, the type
  `text/uri-list`) and nothing else. It opens the files itself, when it likes, and gets what is
  there then. While the drag is under way, each application the pointer passes over can read the
  list.
  - The list is not offered as plain text as well. A program that takes dropped files gets them:
    a file manager, a player, a browser's attach field, a terminal that types the paths of
    dropped files. One that takes only dropped text, such as a text field of a web page or a
    terminal that pastes what is dropped, gets nothing, so no path is typed into it and no line
    is run.
  - The list is handed over a file at a time. An application that stops reading it gets fewer
    files than were dragged, never a wrong one.
- **Tried again.** A press that became a drag is not the first click of a double click: when a
  drag does not start (refused, let go at once) and you press the entry again right away, that
  press is a click, and the entry is not opened. The other side of it: if the pointer moves the
  drag distance during the first press of a double click, that double click does not open the
  entry. Click it twice again. On X11, where nothing can be dragged, the same holds.
- **What is refused**, with the reason in the status bar, and then nothing is dragged, not even
  the other entries of a selection:
  - `..`, a broken link, and what is neither a file nor a folder (a device, a FIFO, a socket);
  - a link that is absolute or leads out of the folder shown. A link that stays inside it is
    dragged, and the status bar says where it leads: the other application reads that file;
  - entries of the trash, of an archive or of an SFTP pane. Search results can be dragged;
  - files of the kernel and devices (`/proc`, `/sys`, `/dev`);
  - an entry that changed on disk since the pane listed it;
  - an entry whose path is too long. Each file's address must fit in 4,096 bytes, and a byte
    that is not a plain ASCII letter, digit or one of `-._~/` takes three there. So a path of
    more than about 1,360 bytes of non-ASCII text cannot be dragged (some 450 CJK characters,
    or 680 Hebrew or Cyrillic letters), though the file system allows 4,096 bytes. Nothing is
    dragged then and nothing is cut short; the status bar says that a path is too long;
  - an entry, or a selection, that had been on the screen for less than half a second when the
    button went down, so that a list that moved under the pointer never has the wrong file
    dragged. Press again.
- **X11.** The window cannot start a drag there. The first try says so in the status bar, once.
- **Dropping onto the window** does nothing.

### Programs in your terminal emulator

The window has no terminal, so a program that needs one runs in your terminal emulator, in a
window of its own:

- the editor (F4, Alt+E, Shift+F4) and `[[open]]` rules with `terminal = true`;
- the [shell](#shell) (Ctrl+O), the [command line](#command-line) and the
  [user menu](#user-menu)'s entries;
- `ssh` asking for a password or a host key ([SFTP](#sftp)), and `udisksctl` asking for
  authorisation;
- [terminal plugins](#terminal-plugins).

Twin starts the first of these that there is:

1. `[gui] terminal` of the config. It is taken at your word: if it is not installed, that is an
   error and Twin looks no further.
2. `$TERMINAL`. One that cannot be used is passed over.
3. `xdg-terminal-exec`, then `x-terminal-emulator`.
4. `ghostty`, `kitty`, `wezterm`, `alacritty`, `foot`, `konsole`, `gnome-terminal`, `ptyxis`,
   `kgx`, `xfce4-terminal`, `xterm`, `cosmic-term`, in that order.

See [`[gui] terminal`](#configuration) for how to write it and which arguments Twin adds. The
command is never run by a shell of Twin's.

What happens then:

- A terminal window opens and the program runs in it, in the folder it would run in under
  `twin-fm`. Once it is open, Twin looks again at the files the program is given; if one changed
  meanwhile, nothing is run.
- The program gets the environment of `twin-gui`, with the terminal's own `TERM` and the like. So
  `$EDITOR`, `$VISUAL` and `$SHELL` are the ones `twin-gui` was started with, which from a desktop
  entry may not be those of your shell's startup file.
- Twin stays usable meanwhile. When the program ends, the terminal window closes, Twin reads both
  panes again and the cursor stays where you have it. With `[shell] pause` on (the default) a
  command of the command line waits for Enter first, and so does a user menu entry unless it has
  `pause = false`.
- Closing the terminal window sends the program SIGHUP. Unless it then exits with status 0, how it
  ended is reported with `(its terminal was closed)`.
- If you close Twin's window first, the program runs on in its terminal: an editor or a shell is
  not ended. A terminal plugin is the exception: it gets SIGHUP, is killed after 2 seconds, and
  its reply is not applied. A terminal plugin's `focus`, `select` and `goto` also follow the rule
  in [the reply](#the-reply): they are dropped if you did anything in Twin meanwhile.
- A login with `ssh` connects the pane when it is done. If the pane has moved elsewhere in the
  meantime, it stays there and the status bar says `Logged in to HOST; connect again`.
- At most 16 programs run in terminals at a time.

**Shell Split** and **Edit Split** cannot run in the window, and the palette says why:
`a terminal multiplexer (tmux or zellij) around Twin, which a window has not`.
`[shell] split = "auto"` has no effect there, also when `twin-gui` was started from tmux or
zellij.

A program that could not be run is reported in the status bar and the error log, after the name
of the action. The command line keeps the line, for the next time you open it.

| Message | What it means |
| --- | --- |
| `no terminal emulator was found to run it in; name yours in the config, as [gui] terminal = "kitty --"` | Nothing in the list above is installed |
| `[gui] terminal: ...` | The program of the setting is not found |
| `starting the terminal: ...` | The emulator could not be started |
| `the terminal PROGRAM did not open: ...` | The emulator ended with a failure without running anything |
| `PROGRAM: the terminal did not open in time; if yours is not the one tried, name it in the config as [gui] terminal` | Nothing ran in the terminal within 15 seconds |
| `the terminal emulator gave no terminal; check [gui] terminal` | What was started is not a terminal emulator |
| `the terminal was closed before the program started` | The terminal window was closed too soon |
| `the terminal was closed; how the program ended is not known` | The connection to the terminal was lost |
| `16 programs run in terminals already; end one first` | The limit above |
| `this Twin was replaced by another version since it started; close it and start it again` | `twin-gui` was upgraded while running |
| `the program Twin runs from is gone (...); start Twin again` | The `twin-gui` program file was removed while running |

### Pictures in the window

Picture [previews](#previews) are drawn at the window's own resolution.

- `[preview] images = "auto"` (the default) and `"kitty"` both draw them that way.
  `"halfblocks"` draws them in half blocks and `"none"` shows only the line about the picture.
- The limits of the [preview](#previews) apply: a file over 64 MiB, a picture over 40 million
  pixels or one that would take more than 256 MiB to decode is not shown, and a line says so.
- A picture is never enlarged by Twin, only by the window. One that would be shown over more than
  2^23 pixels of the screen or over 4096 pixels wide or high (in a pane of a window larger than
  4K) is sent smaller and enlarged.
- If the window cannot draw a picture it was sent, its place stays blank, and the status bar says
  `A picture is not drawn:` with the reason. Only the first such failure is said; it also goes to
  standard error.

### Appearance of the window

**Light or dark.** With `[theme] mode = "auto"` (the default), the window follows the desktop's
colour scheme, at start and when you change it. It asks the settings portal on the session's
D-Bus (`org.freedesktop.portal.Settings`, `color-scheme`). With no portal, no answer or no
preference, it is dark, and nothing says so. `mode = "dark"` and `"light"` decide whatever the
desktop says. The title bar's own light or dark is the desktop's.

**Colours.** The [`[theme]`](#theme) section works as in a terminal, and the window's background
and plain text are the theme's. The window always has true colour, so the rules for terminals with
fewer colours, and `NO_COLOR`, do not apply; `name = "mono"` still draws without colour. The 16
colours of `name = "ansi"`, and of the numbers 0 to 15, are fixed ones. `ls_colors` reads the
`LS_COLORS` that `twin-gui` was started with: a window started from a desktop entry usually has
none, one started from a shell has the shell's. `eza` works.

**Icons.** With `[view] icons = "auto"`, icons show when the installed fonts have the Nerd Font
symbols.

**Fonts and right-to-left text.** The `[gui]` section sets them:

| Setting | Default | Accepted |
| --- | --- | --- |
| `font` | `monospace` (DejaVu Sans Mono, Liberation Mono or Noto Sans Mono, the first installed) | A family name, up to 128 bytes |
| `font_size` | 10.5 points | A number from 6 to 72 |
| `fallback_fonts` | none before Twin's own list | Up to 16 family names |
| `bidi` | `true` | `true` or `false` |

A change applies as soon as the file is saved. A value outside these is a mistake of the
[config file](#configuration), which is then ignored whole. A family that is not installed is
passed over, and the status bar says `[gui]: the font "NAME" is not installed` (or
`[gui]: the fonts "A", "B" are not installed`), once; it also goes to standard error. See
[Configuration](#configuration) for how a font is chosen for a character the main one lacks.
The packages recommend the DejaVu fonts (the `.deb` accepts Liberation instead).

**Right-to-left names.** The names of the entries in the panes are read from the right when
they are Hebrew or Arabic, in both listing modes and on the cursor's row. A name is read from the
side of its first letter: `דוח 2024.pdf` starts at the right of its column with `דוח`, the number
follows to its left with its digits in their order, and the extension is last, at the left. So a
right-to-left name shows its extension at the left: `א.exe` is drawn as `exe.א`. A name that
starts with a Latin letter is read from the left, with a Hebrew word in it turned round where it
stands. Brackets are mirrored where the text runs from the right. A name that is cut keeps its
start at the right, the `…` inside it, and its end and extension at the left. Names stay at the
left of their column. A search result's path is read folder by folder, from the left. A
folder's branch after its name, the folder an item in the trash came from and the titles of
the key bar (a plugin's may be Hebrew) are laid out the same way, each by itself. A name of
Arabic-Indic digits alone is a number, and is drawn as it is stored. Clicks
and drags work on a name as on any other. `[gui] bidi = false` draws every character where it is
stored, as before. What is not there yet is under [Limits of the window](#limits-of-the-window).

The same goes for the lines around the panes, so a name looks the same wherever it is shown:

- A pane's header. The path runs from the left, folder after folder, and each folder's name is
  read by itself; so are an archive's name before its `:` and a host's. The git branch is read
  by itself, with its counts after it, and so is each tab's label after its number. A path that
  is cut keeps its `…` at the left.
- The status line: the entry's name as its row shows it, the owner, a link's target and the
  folder a trashed item came from, each by itself between the ` | ` separators.
- Quick view's and info's borders (the name, and the other pane's folder) and the values info
  shows of a file: name, path, owner and group (the number after the name stays at its right),
  link target, mount point and branch, the label at the left. A value that takes several lines
  is read the same way on each.
- The viewer's title, and the folders in a job's line of the job strip.

**Right-to-left text in the viewer and quick view.** What the viewer (F3) and quick view
(Ctrl+Q) show is laid out by what it is:

- A text file. Each line of the file is a paragraph, read from the side of its first letter. A
  Hebrew or Arabic paragraph is flush right: its full stop is at its left end, a number or a
  Latin word in it keeps its place in the sentence, brackets are mirrored, and when it is
  wrapped, every line of it is read from the right, the one that starts with a Latin word
  too. A paragraph that starts with a Latin letter stays flush left, with the Hebrew in it
  ordered as one text. A line with no letter (`---`, an empty line) is as it was. With
  wrapping off (`w`), a long line keeps its start, at the right, and is cut at the left. The
  text of a PDF and the source of a Markdown file (`r`, or one that is not rendered) are read
  the same way.
- Source code and laid-out JSON. Every line reads from the left; a Hebrew comment or string
  is ordered inside its line as an editor or a terminal that knows Hebrew orders it, by the
  Unicode rules for a line read from the left. So two Hebrew texts on a line with nothing but
  signs between them (a string and the comment after it, a key and its value) are read as
  one: the second is drawn left of the first.
- A git diff (`d`). The diff of source code reads from the left, as code. The diff of any other
  file is of a text: each line is a paragraph as in the file, flush right when it is Hebrew.
  Either way the column of `+` and `-` stays at the left, and the headers read from the left.
- Rendered Markdown. A heading, a paragraph, a list's item and a quote are each read from the
  side of their first letter, with their sign: a Hebrew heading has its `#` at the right, a
  Hebrew list its `-` or its number at the right and its inner list indented from the right,
  a Hebrew quote its bar at the right. A code block reads from the left. In a table every
  cell is read by itself and stays in its column, a Hebrew one at the right of its column.
- A folder's tree, its sizes and an archive's listing. Each name is read by itself, as in a
  pane (a member of an archive folder by folder, and a link's target too); the tree's lines,
  the columns and the bars stay where they are.
- The hex view and pictures have nothing to lay out.

`twin-fm` shows the same documents; there the terminal lays the text out.

**Right-to-left text in text fields.** Whatever is typed into Twin reads the same way: the
prompts of the status line (a new name, a new folder or file, a link's name, a pattern to
select by), a pane's filter and the quick search, the palette's query, and the fields of the
find, connect, pack, multi-rename, owner and conflict dialogs.

- A value is read from the side of its first letter, all of it, as a name is: `דוח 2024.pdf`
  typed into a prompt is drawn `pdf.2024 דוח`. A value that starts with a Latin letter is read
  from the left, with the Hebrew in it ordered where it stands. A value wider than its field
  keeps its side as it scrolls, whatever part of it is in view.
- The cursor is drawn on the character it stands on. After the last character of a
  right-to-left value it is at the value's left end, where the next character will go.
- In a prompt the value stands right after the prompt. In a dialog's field it is flush right
  in the field, as in other programs' entries.
- The keys are what they are in `twin-fm`: Left and Right move through the text in the order
  it is stored, so in right-to-left text Left moves the cursor to the right on the screen and
  Right to the left; Home goes to the first character, at the right, and End after the last.
- The command line and the command history are shell text, read from the left whatever they
  start with: a Hebrew file name in a command is ordered where it stands, as a terminal that
  knows Hebrew shows it. The folder in the command line's prompt is read as a path, and each
  match of a completion as a name.

What is typed is stored, run and saved as it was typed: nothing is added to it.

**Right-to-left text in dialogs.** A name, a path or another text of a file, a drive, a host
or the config that a dialog shows as a value of its own reads as it does in a pane:

- The conflict dialog: the name in question, each side's folder, the name in "New name for
  …", and the name in the status line under it.
- The Multi-Rename table: the old name and the new one, each by itself, with the arrow
  between them where it is.
- The favorites, Recent and the history list: each path folder by folder. The jobs panel:
  the entry a job is working on. The plan of Synchronize Directories: each path, and the two
  folders in its title.
- The titles of the find, pack, owner and permissions dialogs and of the user menu: the name
  or the folder in "Below …", "Pack … into …", "Owner of …", "Permissions of …" and "on …".
- The drive picker: a disk's model, a label, a file system's type, a mount point and the ssh
  hosts. The Connect dialog: the recent targets with their folders, the hosts, and the target
  and folder in the line under the field. A target is read as ssh writes it, from the left:
  the user, the `@`, the host, the port.
- The user menu's keys and titles, and a plugin's title and help in the palette and on the
  help screen. A help text that takes several lines is read as one paragraph, every line from
  the side its first letter is on; the lines stay at the left of their column. A key bound to
  a Hebrew or Arabic letter stays where it is in the list of an action's keys.

A name that is cut keeps its `…` where the cut is: inside the name when it is cut in the
middle, at the left of a path that lost its start.

A sentence of Twin's that names a file is not laid out as a whole: a question ("Delete …?"),
a prompt's label ("Symlink in …, named:"), a notice, an error, a line of the log, a job's
title in the jobs panel. See [Limits of the window](#limits-of-the-window).

### Closing the window

The window's close button asks Twin to quit, as Quit does. While jobs run, Twin asks first, in
the status bar; a `y` counts only after half a second with no key pressed. A program running in a
terminal is not a job and raises no question. When Twin ends it saves what `twin-fm` saves (see
[State](#state)).

SIGTERM, SIGHUP and SIGINT close the window without asking: the jobs are cancelled and the state
is saved, within 5 seconds.

### Limits of the window

- Right-to-left text is laid out in the panes, the lines around them, the key bar, the
  viewer, quick view, the text fields and the values dialogs show (see "Right-to-left names"
  above and what follows it), but not in a sentence of Twin's that names a file: a question
  ("Delete …?"), a prompt's label, a notice, an error, a line of the log, a job's title in
  the jobs panel and the errors of a job. There the line still runs from the left, and only
  each Hebrew or Arabic word or phrase in it is turned round where it stands: a full stop
  that ends a Hebrew sentence is drawn at its right, a Latin word after Hebrew stays at the
  right of it, and a number after a Hebrew word is drawn at its left, so a name in a message
  can look different than in its pane (`א 2024.pdf` is drawn `pdf.2024 א` in the pane and
  `2024 א.pdf` in a message). The folders of a path in a sentence stay in their order.
- In a text field the arrow keys move through the text in the order it is stored, not as it
  is seen, and a click does not place the cursor. An input method's window of candidates
  opens at the start of the status line, not at the cursor.
- In the viewer and quick view:
  - A line of only signs and digits among Hebrew lines stays at the left, and a list item's
    second paragraph in rendered Markdown is read from the left, as a code block is.
  - In source code a Hebrew string and the Hebrew comment after it are drawn in each other's
    place, as everywhere that follows the Unicode rules; a string or a comment is not yet a
    text of its own. A Markdown file's source is read as text, line by line, so the rows of a
    table in it are each turned round by themselves; rendered, the table is right.
  - The marks that say which way a text runs (U+200E, U+200F, the embeddings and isolates) are
    drawn as `?` in both programs and say nothing. `pdftotext` writes them around every
    right-to-left line of a PDF, so such a line is full of `?`, and a Latin line on a
    right-to-left page has its parts in the wrong order.
  - A listing made for one width and shown at another (the viewer on a folder or an archive
    after the window is resized) is wrapped, and a name that was wrapped is not laid out.
    Rendered Markdown shown at a narrower width than it was made for has its lines that no
    longer fit left as they are stored.
- A line that turns out too wide for its box is not laid out, in a pane, quick view, info or
  the viewer alike. A name or a line with a mark that takes a cell of its own after a blank
  (some Indic vowel signs do) is measured a cell wider by the box than by Twin and wrapped,
  in `twin-fm` too. The window then draws such a row as it is stored, with each Hebrew or
  Arabic word turned round where it stands.
- Arabic letters are not joined: each is drawn in the form it has by itself.
- Files are dragged out of the window on Wayland only: on X11 the window cannot start a drag.
  Nothing can be dropped onto the window, on either. A drag offers a copy, never a move, and
  shows no picture of the files under the pointer.
- The preedit text of an input method is not drawn, and its window opens at the bottom left, not
  at the cursor.
- No middle-click paste of the primary selection.
- No folder argument.
- No key changes the font's size. Set `[gui] font_size`.
- The window opens at the same size in pixels whatever font you set.
- The 16 basic colours are not a setting.
- A font family with several widths is drawn in whichever of them is found first (Noto Sans Hebrew
  in its Condensed face).
- On X11 without libxkbcommon, Hebrew, Cyrillic and Greek text cannot be typed.
- No tmux or zellij splits.

### If the window does not work

| What you see | What to do |
| --- | --- |
| `twin-gui: no display: WAYLAND_DISPLAY and DISPLAY are not set` | Start it inside a graphical session; over a plain SSH login use `twin-fm` |
| `twin-gui: the window failed: ...` | The window toolkit could not make the window; the rest of the line says why |
| `no terminal emulator was found to run it in; ...` | Set `[gui] terminal`, as `"kitty --"` or `"alacritty -e"` |
| `[gui]: the font "NAME" is not installed` | Install it, or write the family as `fc-list : family` lists it |
| `A picture is not drawn: ...` | Set `[preview] images = "halfblocks"` |
| `Drag: this window system cannot drag files out of the window (it works on Wayland)` | The window runs on X11; start it in a Wayland session |
| `Drag: the last drag has not ended yet ...` | The application the last drag was dropped on has not finished with it; try again, and restart `twin-gui` if it stays |
| `Drag: the list or the selection just changed; press again` | The entry had been on the screen for less than half a second; press and drag again |

## Configuration

Twin reads `$XDG_CONFIG_HOME/twin/config.toml`, or `~/.config/twin/config.toml` when
`XDG_CONFIG_HOME` is not set. The file is optional, and it sets the keys (and their preset), the theme (also from eza's `theme.yml`), the view, the panes, the previews, the jobs, the copy options, the programs that open files and the [plugins](#plugins). Twin checks
it every two seconds and applies a change right away, without a restart.

```toml
[keymap]
preset = "twin"                  # The keys to start from: "twin", "mc", "tc" or "vim"

[keys]
copy = ["f5", "ctrl+k"]          # Copy on F5 and Ctrl+K, no longer on Alt+C
delete_permanently = []          # No key deletes permanently
switch_pane = ["tab", "ctrl+w"]

[view]
mode = "brief"                   # Both panes start in Brief mode
columns = ["size", "age"]        # Full mode shows only these, in this order
icons = "none"                   # Names without icons
watch = false                    # Panes refresh only on Ctrl+R
folder_branches = true           # Folders that are git repositories show their branch
mouse = true                     # Twin takes the mouse (false leaves it to the terminal)

[panes]
sort = "time"                    # Panes start sorted by time, newest first
show_hidden = false              # Panes start without hidden files

[preview]
syntax = true                    # Highlight source and config files in previews
programs = false                 # Never run pdftotext, pdfinfo or ffprobe for a preview
images = "none"                  # Pictures show a line, not the picture

[history]
zoxide = true                    # Recent also draws on zoxide's directories

[shell]
program = "/usr/bin/fish"        # Ctrl+O and the command line run fish rather than $SHELL
split = "auto"                   # Ctrl+O and F4 open a tmux or zellij pane when Twin is in one
pause = false                    # Come back from a command at once, without "Press Enter"

[archives]
enter = true                     # Enter on a zip or a tar browses it as a folder

[ssh]
program = "/usr/bin/ssh"         # The ssh client of SFTP panes

[gui]
terminal = "kitty --"            # Where Twin's window (twin-gui) runs programs that need a terminal
font = "JetBrains Mono"          # The font of Twin's window
font_size = 11                   # Its size, in points
fallback_fonts = ["Noto Sans Hebrew"]   # Tried first for the characters the font lacks
bidi = true                      # Hebrew and Arabic names read from the right; false draws them as stored

[jobs]
concurrency = 4                  # Run up to 4 copies, moves, trashes and deletes at once

[copy]
symlinks = "link"                # Copy a symlink as a link ("follow" copies what it points at)
preserve_owner = false           # Give copies the owner and group of their sources
verify = false                   # Read each copied file back and compare its sha256
```

- `[keymap] preset` is `"twin"` (the default), `"mc"`, `"tc"` or `"vim"`: the keys `[keys]`
  starts from. `[keymap] type_to_search` (`true`, but `false` in the vim preset) says whether
  typing in a pane starts the quick search. See [Key presets](#key-presets).
- Each line of `[keys]` names an action, by its name in the [shortcut table](#shortcuts), and lists the keys
  that run it. They replace the action's default keys (or the preset's), and an empty list leaves it with none.
  An action the file does not name keeps its default keys, except any the file gives to another
  action.
- The action `delete` is now `trash` and `delete_permanently`. A config that still names `delete`
  is an error that says so, and changes nothing.
- Keys are written as in the tables, in any case: `Alt+C`, `ctrl+shift+f5`, `F10`. The
  modifiers are ctrl, alt, shift, meta, hyper and super, in any order. A capital letter with a
  modifier is written with Shift: Alt+Shift+C is `alt+shift+c`.
- The history actions are `back`, `forward` and `history`. Ctrl+\ is a backslash, which TOML
  needs escaped: write it `'ctrl+\'` or `"ctrl+\\"`.
- The names of keys are Bubble Tea's: `enter`, `tab`, `esc`, `backspace`, `space`, `up`,
  `down`, `left`, `right`, `home`, `end`, `pgup`, `pgdown`, `insert`, `delete`, `f1` to `f63`,
  and rarer ones such as `menu`, `printscreen` or `mediaplay`.
- With Alt or Ctrl, write the Latin letter even if you type in another layout: Twin reads these
  shortcuts by the key's place on a US layout (see [Shortcuts](#shortcuts)).
- The keys that move around the pane stay with it and cannot run an action: `up`, `down`,
  `left`, `right`, `pgup`, `pgdown`, `home`, `end`, `enter`, `esc`, `backspace`, `shift+up` and
  `shift+down`.
- An action may have a key that types: a character such as `+`, `=` or `Q`, or `space`. It runs
  only while the quick search is empty; once the search has text the key types into it. In a
  dialog the key types too, so it never closes one. Give such keys to an action knowing that a
  name cannot be searched for from its first character.
- A keypad key, alone or with Shift (`plus`, `minus`, `mul`, `div`), reads as the character it
  types, so `plus` is `+`. With Alt or Ctrl it stays a key of its own: `ctrl+plus`.
- The key bar shows an action when it has a function key, F1 to F12, under the title of the action.
- `[view] mode` is `"full"` (the default) or `"brief"`. A changed `mode` sets both panes to it;
  other edits to the file keep the mode Alt+T gave each pane.
- `[view] columns` lists the Full mode columns after the name, which is always first and cannot
  be listed: `"git"`, `"size"`, `"age"` and `"perms"`. Left out, all show; an empty list shows
  none. An unknown or repeated column is an error. Narrow panes still drop columns from the right.
- `[view] git` is `true` (the default) or `false`. `false` never starts git, and hides the git
  column and the branch in the header. It applies as soon as the file is saved.
- `[view] watch` is `true` (the default) or `false`. `false` stops watching the panes'
  directories; `true` starts again. It applies as soon as the file is saved. See
  [Refreshing the panes](#refreshing-the-panes).
- `[view] folder_branches` is `true` or `false` (the default). `true` shows the checked-out branch
  after the name of each subfolder that is a git repository. It applies as soon as the file is
  saved. See [Folder branches](#folder-branches).
- `[view] mouse` is `true` (the default) or `false`. `false` leaves the mouse to the terminal, so
  it can select text. It applies as soon as the file is saved. See [Mouse](#mouse).
- `[view] icons` is `"auto"` (the default), `"nerd"` or `"none"`. Icons are Nerd Font glyphs, so
  the terminal's font must have them. `auto` shows icons on kitty, WezTerm and Ghostty, which
  come with the Nerd Font symbols; Twin detects them from `TERM`, `TERM_PROGRAM`,
  `KITTY_WINDOW_ID`, `WEZTERM_PANE` and `GHOSTTY_RESOURCES_DIR`, so a tmux or screen session
  started inside one of them counts too. `nerd` always shows icons. `none` never does: names
  stand alone, the ASCII mode. Any other value is an error.
- `[panes]` sets how the panes start and applies as soon as the file is saved. `sort` is
  `"name"` (the default), `"ext"`, `"time"` or `"size"`; `reverse` (`false`) turns the
  order around; `dirs_first` (`true`) lists folders before files; `natural` (`true`) compares
  digits as numbers; `show_hidden` (`true`) shows hidden files. A pane keeps the order or the
  hidden-files choice you gave it with a key until the config changes that setting. Any other
  value is an error.
- `[preview]` sets what the [previews](#previews) show, and applies as soon as the file is saved.
  `syntax` (`true`) highlights source and config files; `false` shows plain text (JSON is still
  laid out). `markdown` (`true`) renders Markdown; `false` highlights it as source. `programs`
  (`true`) lets a preview run `pdftotext`, `pdfinfo` and `ffprobe` on a local file; `false` never
  runs one, and a PDF, audio or video file then shows a note. `images` is `"auto"` (the default),
  `"kitty"`, `"halfblocks"` or `"none"`: `auto` uses the Kitty graphics protocol on kitty and
  Ghostty with true colour or 256 colours, else half blocks; `kitty` uses the protocol on any
  terminal; `halfblocks` always draws half blocks; `none` shows the line about the picture and
  nothing more. Any other value is an error. In Twin's window (`twin-gui`), `auto` and `kitty`
  both draw the picture at the window's own resolution, pixel for pixel where the picture is
  large enough; `halfblocks` and `none` are as in the terminal.
- `[history] zoxide` is `false` (the default) or `true`. When true, Twin runs
  `zoxide query -ls` once per session (it gives up after 2 seconds) and ranks its existing
  directories into Recent along with Twin's own visits. They are never saved in `state.json`, and
  Twin never writes to zoxide. Turning it off drops them; turning it on again reads zoxide again.
  Any other value is an error.
- `[shell] program` is the shell Ctrl+O runs: an absolute path, or a name looked up in `PATH`
  when it runs. It is one program, without arguments. Left out, it is `$SHELL`, else `/bin/sh`.
  An empty value, a relative path such as `bin/sh` or a name with blanks is an error. See
  [Shell](#shell). The [command line](#command-line) runs its lines in the same shell.
- `[shell] pause` is `true` (the default) or `false`. When true, Twin waits for Enter after a
  command of the [command line](#command-line); when false, it comes back at once.
- `[shell] history_size` is how many lines the command line's history file keeps, from 0 to
  100000; the default is 1000. 0 keeps no file. A number outside that is an error.
- `[shell] split` is `"off"` (the default) or `"auto"`. With `auto`, Ctrl+O, F4 and Shift+F4
  run the shell or the editor in a new pane of the tmux or zellij Twin runs in, and in Twin's
  terminal when there is none. Any other value is an error. See
  [Splits in tmux and zellij](#splits-in-tmux-and-zellij).
- `[archives] enter` is `true` (the default) or `false`. `false` makes Enter open a zip or a
  tar with its program, as any other file, rather than enter it. See [Archives](#archives).
- `[ssh] program` is the ssh client of [SFTP](#sftp) panes: an absolute path, or a name looked
  up in `PATH`; the default is `ssh`. It is one program, without arguments: options go in
  `~/.ssh/config`. A blank value, a relative path or a name with blanks is an error.
- `[gui]` is for Twin in a window of its own (`twin-gui`), which reads the same file. `twin-fm`
  checks the section and does nothing with it. See [The window](#the-window-twin-gui).
- `[gui] terminal` is the terminal emulator where Twin's window runs what needs a terminal: the editor,
  the shell, the [command line](#command-line), `[[open]]` rules and `[[menu]]` entries that run in
  Twin's terminal, [terminal plugins](#terminal-plugins), `ssh` asking for a password and `udisksctl` asking for authorisation. It is the
  program and its arguments, split into words as a shell splits them, but never run by a shell. Twin
  adds the command to run after them, so end with the argument after which your terminal takes one:
  `kitty --`, `alacritty -e`, `ghostty -e`, `wezterm start --`, `gnome-terminal --`, `konsole -e`,
  `foot`, `xterm -e`. There is no placeholder. A blank value or a relative path is an error. It
  applies to the next program run.
  - Twin knows ghostty, kitty, wezterm, alacritty, foot, konsole, gnome-terminal, ptyxis, kgx,
    xfce4-terminal, xterm and cosmic-term. For one of these it adds that last argument itself
    unless yours end with `--`, `-e` or `-x`, so `"kitty"` and `"xterm -fa Mono"` are enough. Any
    other program is run as you write it.
  - Left out, Twin takes `$TERMINAL`, read the same way, except that an unknown terminal given as
    one word gets `-e`. If yours takes the command otherwise (some take a single string after
    `-e`), spell it out in `[gui] terminal`. A `$TERMINAL` that is not installed is passed over: then
    come `xdg-terminal-exec`, `x-terminal-emulator` and the terminals above, in that order.
- `[gui] font` is the font Twin's window draws its text in: the name of a family that is installed,
  as `fc-list : family` lists it, in any case (`"JetBrains Mono"`). It should be a monospace one: a
  cell is as wide as its letter M. Left out, it is `monospace`: DejaVu Sans Mono, Liberation Mono
  or Noto Sans Mono, the first of them that is installed. `monospace`, `sans-serif` and `serif`
  can be written too. A family that is not installed is said in the status bar, once, and the
  window's own font is used. A value that is not a name in quotes, a blank one and one with a
  character that is not text are errors.
- `[gui] font_size` is the size of that font in points, from 6 to 72, whole or not (`11`, `10.5`);
  the default is 10.5. A point is 1/72 inch, and the window counts 96 pixels to the inch before
  the display's scale, so 12 points are 16 pixels at a scale of 1 and 24 at a scale of 2: the
  number means what it means in a terminal emulator's config. Anything else is an error.
- `[gui] fallback_fonts` is a list of families, tried in their order for a character the font does
  not have (`["Noto Sans Hebrew", "Noto Sans Arabic"]`). After them Twin's window tries, of those
  installed, DejaVu Sans Mono, Liberation Mono, Cousine, Noto Sans Mono, DejaVu Sans, Noto Sans,
  Noto Sans Hebrew, Noto Sans Arabic, Noto Sans Thai, Liberation Sans, Arimo, FreeMono and
  FreeSans, plain faces all of them, the monospace ones first since their letters fill a cell;
  what none of them has (colour emoji, Chinese, Japanese and Korean, icons) is drawn in the first
  installed font that has it. Whatever the font, a character is drawn in its own cell, made
  smaller if it is wider than that. A character two cells wide is looked for in your families
  only. A family that is not installed is said once and passed over. At most 16 families; a value
  that is not a list of names is an error.
- `[gui] bidi` has Twin's window lay right-to-left text out in the order it is read: `true`, the
  default, or `false`, which draws every character where it is stored, so that Hebrew and Arabic
  read backwards. See "Right-to-left names" under [The window (twin-gui)](#the-window-twin-gui)
  for what is laid out. Anything but `true` or `false` is an error. `twin-fm` does nothing with
  it: there the terminal lays the text out.
- The three font settings apply as soon as the file is saved: the cells are measured again and the
  panes laid out for the new grid, in a window of the same size. `twin-fm` draws in its terminal's
  font and uses none of them.
- `[jobs] concurrency` is how many jobs run at once, from 1 to 16; the default is 2. A number
  outside that is an error. It applies as soon as the file is saved, to the jobs queued
  and to the next ones.
- `[copy] symlinks` is `"link"` (the default) or `"follow"`. `link` copies a symbolic link as a
  link to the same target. `follow` copies what the link points at: its contents, for copies and
  for moves across drives. A move on one drive still moves the link itself. Some links are
  skipped and reported, and the rest of the batch goes ahead: a loop, a link to a folder above
  the one being copied, a link to the destination or into it, or to the copy being made, a link
  to a folder on another mount inside a tree, and a link to nothing. A link to a file inside a
  folder is followed wherever it points, `/proc` and `/sys` included. A move across drives
  removes the link, never its target, and cannot be undone. An item with a skipped link stays
  where it was. Any other value is an error.
- `[copy] preserve_owner` is `false` (the default) or `true`. `true` gives each copy (file,
  folder or link) the owner and group of its source. It is best effort: a copy whose owner
  cannot be kept (changing an owner usually needs root) is still made, owned by you, and the
  status bar says `Owner not kept on N copies (not permitted)…`. The job still ends as done.
  A user may give a file any group they belong to, so the group is kept more often than the
  owner.
- `[copy] verify` is `false` (the default) or `true`. `true` hashes each file with sha256 while
  it is read. Before the file is put in place, Twin syncs it, asks the kernel to drop it from
  the cache, reads it back and compares. On a mismatch the file fails like any other error: the
  destination is unchanged and, for a move, the source is kept. It catches corruption on the
  way to the drive (memory, the filesystem, the driver, the cable) on ext4, xfs, btrfs and the
  like, but not data that only the drive's own cache holds. On tmpfs, FUSE and network
  filesystems the kernel may serve the read from its page cache, so there it only compares the
  cache with the source. It is slower: every file is synced, and reflinks and
  `copy_file_range` are not used because Twin reads the data itself. The reading back counts
  as progress, so the byte totals of the job are doubled and the file's name shows
  `(verifying)`.
- A change to `[copy]` applies to the next copy or move; a job already made keeps what it had.
- `left` and `right` stay with the pane (they move a column in Brief mode), so binding them is
  an error: a config that does so leaves the default keys until it is fixed.
- A mistake is reported in the error log, and the whole file is then ignored, so the keys stay
  as they were. A mistake is invalid TOML, an unknown setting or action, an unknown key or
  modifier, a key that stays with the pane, a key given to two actions, or Quit left without a
  key. The same goes for a mistake in the [theme](#theme).

#### Open rules

`[[open]]` rules choose the program that Enter runs on a file. Each is a table in the file, and
the order is the order of trying:

```toml
[[open]]
match = "*.pdf"
command = ["zathura"]            # the path is added as the last argument

[[open]]
mime = "video/*"
command = ["mpv", "--vo=tct", "{}"]
terminal = true                  # runs in Twin's terminal, then Twin reads the panes again
```

- `match` is a pattern for the file's name, case-insensitive, with no `/`.
- `mime` is a content type (`application/pdf`) or a family (`image/*`), detected from the first
  3 KiB of the file. Parent types count: `text/plain` matches HTML and Go source.
  `application/octet-stream` matches only files of an unknown type. `*` is allowed only as the
  whole subtype.
- A rule with both `match` and `mime` needs both to match. The first rule that matches wins.
- `command` is the program and its arguments. `{}` is replaced by the file's path, anywhere in
  an argument (`--file={}`); a command without `{}` gets the path as its last argument.
- The command never runs through a shell. `{}` cannot be the program itself, so the path is
  never run.
- `terminal = true` runs the program in Twin's terminal and reads the panes when it exits.
  Otherwise it starts detached, in its own session with its input and output on `/dev/null`.
- A mistake in a rule (neither `match` nor `mime`, a `match` with `/`, an invalid pattern or type, no command, `{}` as the program) is
  reported as `open[N]`, N counting from 1, and the whole file is then ignored.

Never put `{}` inside the script of `sh -c '...'`: a name with a quote or `$(...)` would run as
code. Pass the path as an argument instead, where the shell reads it as data:

```toml
[[open]]
match = "*.pdf"
command = ["sh", "-c", "prog \"$1\"", "sh", "{}"]
```

#### Menu entries

`[[menu]]` entries make up the [user menu](#user-menu) (F2). Each is a table, and the order is
the order in the menu:

```toml
[[menu]]
title = "Compress"
key = "c"
command = "tar czf %f.tar.gz %s"
confirm = true
when = "selection"
pause = false
```

- `title` is the text in the menu. Required.
- `key` is one printable character that runs the entry from the menu. Optional; each key may be
  used once.
- `command` is the shell command, with the [placeholders](#placeholders). Required.
- `confirm` asks "Run <title> on <what>?" before it runs. Default `false`. The question ignores a
  key typed at once, as the other dialogs do.
- `when` limits where the entry is listed: `file` (the cursor is on a file), `dir` (on a
  folder), `selection` (something is selected), or a pattern for the name under the cursor, which
  ignores case (`*.png` takes `A.PNG`) and has no `/`. With `%s` or `%S` every entry they give
  must match the pattern. To match a file literally named `file`, write `[f]ile`. Without `when`
  the entry is listed whenever its placeholders have something to stand for: `%f` and `%F` need an
  entry under the cursor, `%s` and `%S` a selection or one.
- `pause` is `true` by default; see [User menu](#user-menu).
- A mistake (an empty title or command, a key that is not one character or is used twice, a
  command the placeholder rules refuse, an invalid `when`) is reported as `menu[N]`, N counting
  from 1, and the whole file is then ignored.

#### Plugin entries

`[[plugin]]` entries are the [plugins](#plugins). Each is a table:

```toml
[[plugin]]
name = "wordcount"
title = "Word Count"
help = "Count the words of the file under the cursor"
program = ["wc-plugin", "--json"]
when = "file"
timeout = 10
sources = "local"
```

- `name` makes the action `plugin.NAME`, for `[keys]`. Required: letters, digits, `_` and `-`,
  a letter or digit first, at most 64, each name once.
- `title` is the label in the palette and the key bar; the name when left out.
- `help` is the line of the help screen and the palette. Neither, nor `when`, may have control
  or format characters.
- `program` is the program and its arguments, with no shell. Required. The first word is an
  absolute path or a name to look up in `$PATH` (a relative path with a `/` is refused).
- `when` limits when it runs, as a [menu entry's](#menu-entries): `file`, `dir`, `selection`, or a
  name pattern, which every entry it acts on (the selection, or the entry under the cursor) must
  match. Without it the plugin always runs.
- `timeout` is in seconds, 1 to 120; 10 by default. Not for a terminal plugin.
- `sources` is `local` (the default: the active pane is on the local filesystem, the trash or
  search results, and the other pane is sent only when it is one of those too) or `any` (any pane,
  with labelled paths for the others; see [The request](#the-request)).
- `terminal = true` runs it in Twin's terminal, not as a job (see
  [Terminal plugins](#terminal-plugins)); `false` by default.
- A key in `[keys]` for `plugin.NAME` with no such plugin is an error. Write the name in quotes,
  `"plugin.NAME" = ["alt+g"]`; Twin says so when they are missing. A mistake is reported as
  `plugin[N]`, N counting from 1, and the whole file is then ignored.

## Theme

The `[theme]` section of `config.toml` sets the colours. Without it Twin uses the Catppuccin theme
in the mode that fits the terminal.

```toml
[theme]
name = "gruvbox"
mode = "dark"

[theme.colors]
dir = "#8ec07c"
cursor = 238
"git.modified" = "#fe8019"
```

- `name` is `catppuccin` (the default), `tokyonight`, `gruvbox`, `nord`, `ansi` or `mono`.
  `ansi` uses only the terminal's own 16 colours. `mono` uses no colour at all (see below).
- `mode` is `auto` (the default), `dark` or `light`. `auto` follows the terminal's background:
  Twin asks the terminal for it at start, and uses the dark mode until the terminal answers
  (or if it never does). Every theme but `mono` has a dark and a light mode, `ansi` included:
  both of its modes use the terminal's own 16 colours, the light one those that read on a light
  background. Nord has no light theme of its own, so its light mode is Polar Night text on Snow
  Storm.
  - In Twin's window (`twin-gui`), `auto` follows the desktop's colour scheme, light or dark, at
    start and whenever you change it while Twin runs. The window asks the desktop's settings
    portal (`org.freedesktop.portal.Settings`, the key `color-scheme`), which GNOME, KDE Plasma,
    COSMIC and others answer. A desktop with no portal, or with no preference set, gives the dark
    mode. `dark` and `light` decide whatever the desktop says.
  - The window's own colours are the theme's: its background is `bg` and text with no colour of
    its own is `fg`, so a light theme is a light window. In a terminal those two are the
    terminal's own. With `mono` the window is dark or light all the same, in two fixed colours.
- `[theme.colors]` overrides single colours of the chosen theme, in both modes. A colour is
  `"#rrggbb"`, `"#rgb"`, or a number from 0 to 255 for one of the terminal's 256 colours (0 to
  15 are its basic ones), bare or in quotes. A name with a dot is written quoted
  (`"git.modified" = "#fe8019"`) or as a dotted key (`git.modified = "#fe8019"`).

The colours, by name. A name marked reserved is part of the theme, but nothing is drawn with it
yet.

| Name | What it colours |
| --- | --- |
| `accent` | The focus: the search chip, the preview and favorites borders |
| `fg` | Text on the theme's own surfaces |
| `muted` | Secondary text: separators |
| `subtle` | Text one step quieter than `fg`: the status bar, the modifier chip |
| `bg` | The theme's background, used as the text on a coloured chip (the error toast, notices, questions) |
| `surface` | Bars: the status bar, the labels of the key bar, prompts |
| `overlay` | A second surface: popups |
| `border` | The border of the inactive pane |
| `border.active` | The border of the active pane |
| `dir` | Directories |
| `exec` | Executable files |
| `symlink` | Symbolic links |
| `symlink.broken` | Broken symbolic links |
| `selected` | The name of a selected entry |
| `cursor` | The cursor row in the active pane |
| `cursor.fg` | Text on the cursor row, for an entry whose own colour does not read there |
| `cursor.inactive` | The cursor row in the inactive pane |
| `error` | Errors: the toast and the error log |
| `warning` | Questions: confirm and overwrite |
| `info` | Information: notices such as a copied path |
| `success` | Success |
| `git.modified` | The `M` mark, and the changed count in a pane header |
| `git.staged`, `git.untracked` | The `●` and `?` marks |
| `git.conflicted` | The `U` mark, in bold |
| `git.ignored` | Ignored files (reserved) |
| `size.b`, `size.kb`, `size.mb`, `size.gb` | The size scale, from bytes to gigabytes |
| `age.hour`, `age.day`, `age.month`, `age.older` | The age gradient: changed within the hour, the day, the month, before |
| `hint.key` | The function key numbers in the key bar, and the keys on the help screen |
| `hint.label` | The labels in the key bar |

In a pane's border, the active pane's path is `accent` in bold and the inactive one's `subtle`;
the branch is `info`, the ahead/behind counts, the free space and the item count `subtle`, the
changed count `git.modified`, and the selection count `selected` in bold.

What the terminal can show:

- With 256 colours, Twin converts the theme's colours to the nearest ones.
- With 16 colours, Twin uses the `ansi` theme whatever `name` says, and `[theme.colors]` is not
  used (the colours were chosen for another theme), unless `name = "ansi"`. The error log notes
  this once each time the config is read.
- With no colour (a terminal that has none, or `NO_COLOR` set), or with `name = "mono"`, Twin
  draws without colour: the cursor is reverse video (faint in the inactive pane), directories are
  bold, selected entries are underlined, and the active pane has a double border. `[theme.colors]`
  is not used, and the log says so as above.

With `ls_colors = true` in `[theme]` (off by default), names take their colours from the
`LS_COLORS` variable, as GNU `ls` draws them:

```toml
[theme]
ls_colors = true
```

- Twin reads the file types `fi di ln or pi so bd cd su sg ex tw ow st` and the `*suffix` entries
  (`*.tar=01;31`). The last matching suffix in the variable wins. Case matters only between
  entries that differ by case alone and have different colours (`*.Z` and `*.z`); otherwise a
  suffix matches in any case.
- `ex`, `su`, `sg`, `tw`, `ow`, `st` and `or` with an empty value, `0` or `00` are not set: the
  file takes the next rule, as in `ls`.
- A kind of entry that `LS_COLORS` does not mention keeps the theme's colour. A selected entry
  keeps the theme's `selected` colour.
- On the cursor row an `LS_COLORS` colour stays only at a contrast of 3:1 against the cursor,
  otherwise the name takes `cursor.fg`. Of the style only bold carries over.
- `mono`, and a terminal with no colour, ignore `LS_COLORS`.
- An entry Twin cannot read is skipped without a message, as `ls` does. A change to the setting
  applies within two seconds; Twin reads the variable once, at start.

With `eza` in `[theme]`, Twin takes colours from the `theme.yml` of
[eza](https://eza.rocks), so the panes match `eza -l`:

```toml
[theme]
eza = true                          # find theme.yml as eza does
# eza = "~/themes/eza/onedark.yml"  # or name the file
```

- `eza = true` reads `$EZA_CONFIG_DIR/theme.yml` when `EZA_CONFIG_DIR` is an absolute path,
  otherwise `$XDG_CONFIG_HOME/eza/theme.yml` (`~/.config/eza/theme.yml`); `theme.yaml` in the
  same folder when there is no `theme.yml`. With `EZA_CONFIG_DIR` set, Twin does not fall back
  to the XDG folder. A relative `EZA_CONFIG_DIR` is not used (eza would read it from its
  working folder) and the error log says so. Without a file the theme keeps its own colours,
  and the error log says where Twin looked; a `theme.yml` that is a symlink to nothing is
  reported as an error. A path (absolute, or starting with `~/`) is read as given, and a
  missing file is an error.
- Colours are written as eza writes them: a name, in any case (`Black`, `Red`, `Green`,
  `Yellow`, `Blue`, `Purple` or `Magenta`, `Cyan` and `White` are the terminal's colours 0 to
  7; `DarkGray`, `LightRed`, `LightGreen`, `LightYellow`, `LightBlue`, `LightPurple` or
  `LightMagenta`, `LightCyan` and `LightGray` its bright ones, 8 to 15; `Default` is the
  terminal's text), a number from 0 to 255, or `"#rrggbb"`. A style is a
  mapping such as `{foreground: Blue, is_bold: true}`.
- What Twin uses, and the colour it sets:

  | `theme.yml` | Twin's colour |
  | --- | --- |
  | `filekinds.directory` | `dir` |
  | `filekinds.executable` | `exec` |
  | `filekinds.symlink` | `symlink` |
  | `broken_symlink` | `symlink.broken` |
  | `git.modified` | `git.modified` |
  | `git.new` | `git.untracked` |
  | `git.conflicted` | `git.conflicted` |
  | `git.ignored` | `git.ignored` |
  | `size.number_byte`, `number_kilo`, `number_mega`, `number_giga` | `size.b`, `size.kb`, `size.mb`, `size.gb` |
  | `punctuation` | `muted` (separators, permissions) |
  | `filenames.NAME.filename` | A file of that whole name |
  | `extensions.EXT.filename` | A file whose name ends in `.EXT`, in any case |

  For the colours of the table Twin takes the foreground only. A name's style from `filenames`
  or `extensions` keeps its foreground, bold and italic; its background, underline and reverse
  are left out, so the cursor row and the selection still read. They colour regular files that
  are not executable, as in eza (an executable has `exec`), with or without `ls_colors`. An
  extension's key matches in any case (`RS` as `rs`); eza is stricter and matches only a key in
  lower case.
- The rest of eza's theme is not used: `perms`, `users`, `links`, `git_repo`, `date`, `inode`,
  `blocks`, `header`, `octal`, `flags`, `security_context`, `file_type`, `symlink_path`,
  `control_char`, `broken_path_overlay`, the other keys of `filekinds`, `size` and `git`, and the
  icons (Twin has its own, see `[view] icons`). The error log lists the ones a file has, once
  each time the config is read. Keys eza does not know are ignored, as eza ignores them.
- Precedence, as in eza, which lays `LS_COLORS` over its `theme.yml`: a colour of the table
  comes from `[theme.colors]`, else from `theme.yml`, else from the theme. With
  `ls_colors = true`, `LS_COLORS` comes over these, as it always does: a type it sets (`di`,
  `ex`, `ln`, `or`...) wins over the kind's colour, and a suffix it matches (or `su`, `sg`) wins
  over `filenames` and `extensions`. Its `fi`, the colour of any file, does not: a name's colour
  from `theme.yml` beats it, as in eza. Twin does not read `EZA_COLORS`.
- On 16 colours (unless `name = "ansi"`), with no colour and with `mono`, `theme.yml` is not used,
  as `[theme.colors]` is not.
- Twin reads the file when it reads the config, and again when either changes (within two
  seconds). A file it cannot read (not a regular file, over 64 KiB, not UTF-8, not YAML, more
  than 20,000 YAML nodes) is reported and left out; a value it cannot read is reported and
  left out, and the rest of the file is used. A mistake in `theme.yml` never makes Twin ignore
  `config.toml`.

On the cursor row, an entry keeps its own colour (directory, executable, link) only where it
reads on the cursor's background, with a contrast of at least 3:1; otherwise its name takes the
`cursor.fg` colour. A selected entry under the cursor is bold and underlined. On a 16-colour
terminal the name always takes `cursor.fg`, since Twin cannot know the real shades.

A change to the `[theme]` section applies within two seconds, like the keys. A mistake (an
unknown theme, mode or colour name, or a value that is not a colour) is reported in the error
log, and the whole file is then ignored, so the colours and the keys stay as they were.

## State

Twin remembers some things between sessions in `$XDG_STATE_HOME/twin/state.json`, or
`~/.local/state/twin/state.json`. It writes that file itself:

- the favorites, as soon as they change;
- the directories visited, as a `frecency` map of path to a visit count and the time of the last
  visit, a few seconds after visits;
- the right pane's directory, when Twin quits or its terminal is closed (`right_dir`). Next time
  the right pane opens there, unless the directory is gone;
- the [tabs](#tabs) of both sides, when Twin quits or its terminal is closed: for each side a
  list of tabs and the one shown. A tab has a `dir` and, all optional, `sort`, `reverse`,
  `dirs_first`, `natural` and `filter`. A tab saves only the parts of its order that differ from
  `[panes]`; the rest follows the config, also when the config changes between sessions. Tabs on
  something other than the local filesystem are not saved;
- the last 10 [SFTP](#sftp) targets connected, newest first, when a connection is made or one
  is forgotten (`remotes`: `host`, and when given `user`, `port` and the absolute `path` the pane
  opened on). Only these strings are kept, never a password. When Twin starts, an entry that is
  not a target ssh can be given, or whose path is not a clean absolute path, is left out. Two
  Twins keep each other's targets, and a target forgotten stays forgotten.

When Twin starts, a tab whose directory is gone is left out. If it starts outside the directory
of the first saved left tab, a new first tab opens on the working directory and the saved tabs
follow it, so the left side shows the working directory as before. If no tab of the right side
can be restored, the right side opens on `right_dir`, else on the working directory. Between two
Twins the last one to quit wins for the tabs.

The command line's history is not in `state.json`, since a command may hold a secret: it has a
file of its own, `history` beside it (see [Command line](#command-line)), with a
`history.lock` beside that.

A save changes only what changed. So two Twins running at once keep each other's changes, and
if both change the favorites, the later change wins; visits from several Twins add up. Twin
creates an empty `state.json.lock` next to `state.json` and locks it during each save, so two
Twins never lose each other's changes. Counts are aged once they pass 10000 visits in all, and
only the 500 directories ranked highest are kept. Twin never writes over a file it cannot
read. If the file cannot be read when Twin starts, Twin says so and saves no favorites and no
visits in that session, so that it does not write its defaults over the file once you fix it; restart Twin
after fixing it.

## Errors

A failed operation shows in red in the status bar for five seconds; when a copy or move had
several failures, the toast names the first and counts the rest. Every error is kept in the error
log (Alt+L) with the time it happened, up to the last 500, until Twin quits.

The log opens in place of the active pane, newest entry at the bottom:

| Key | Action |
| --- | --- |
| `↑` `↓` or `k` `j` | Scroll by a line |
| `PgUp` `PgDn` | Scroll by a page |
| `Home` or `g`, `End` or `G` | Oldest or newest |
| `Esc`, `q` or `Alt+L` | Close |

A directory that cannot be opened (no permission, for example) leaves the pane where it was and
reports why. A directory with some entries that cannot be read is shown with the others, and the
error says which entry and how many more. After a reload the cursor stays on the same file, even
if it moved in the list. A listing that arrives after the pane went elsewhere is dropped.

## Stability

From 1.0.0 Twin follows [Semantic Versioning](https://semver.org/). Within 1.x:

- No `config.toml` setting, no value it accepts, no action name (the names in the shortcut
  table, which `[keys]` uses), no `state.json` field and no field of the
  [plugin](#plugins) API v1 (what a plugin is given and what it may answer, `TWIN_PLUGIN_API=1`)
  is removed, and none changes its meaning. A new one may be added; a plugin and a config
  written for 1.0 keep working in every 1.x.
- A rename keeps the old name working, with a notice in the error log (Alt+L), for the whole
  minor series that follows it: a setting renamed in 1.3 works under both names through 1.4.
  An old setting name is mapped to the new one when the config is read (`renamedSettings` in
  `config.go`), and an old action name in `[keys]` to the new action (`renamedActions`). One
  that no single new name replaces is an error that says what to write. A change that cannot
  keep an old name working is made in a new major version.
- Default keys of the `twin` preset, the look of the screen, the text of messages and the
  exact output of previews may change in a minor version; the presets `mc`, `tc` and `vim`
  follow the programs they imitate, so their keys may be added to. What a key does
  (a destructive action asking first, a copy never overwriting without a question) does not
  get weaker.
- The command line (`twin-fm --cwd-file`, `--shell-init`, `--version`, `--help`), the
  environment variables listed in the man page (`man twin-fm`) and the paths of the config, the
  state and the history keep their meaning.
- A fix for a safety problem may change any behaviour that it needs to.

The [changelog](CHANGELOG.md) lists every change by version.

## Known limitations

These are tracked in the [roadmap](Twin%20%E2%80%94%20Roadmap.md).

- The trash panes are not watched: after a change from outside, press Ctrl+R.
- In a compressed tar, each file viewed (F3, quick view) is unpacked from the start of the
  archive, and so is a copy out of a hard link or of a folder whose files are spread through it.
- In a 7-Zip archive every file viewed or copied out runs 7-Zip once, and in a solid archive
  (the usual kind) that unpacks its block up to the file: copying many small files out of a big
  solid archive is slow. The preview lists only a 7z archive on a local file.
- The time taken of a job in the jobs panel includes the time it was paused.
- A bind mount of the same filesystem is detected through the kernel's mount ID, which kernels
  before 5.8 do not give. There Twin cannot tell one inside a tree being deleted, copied or moved
  from the rest of it, and may refuse a btrfs subvolume as another filesystem.
- Plugins are programs started by Twin as you, with no sandbox beyond the checks on the program
  and its limits; there is no embedded scripting language. A plugin's reply moves the panes and
  never changes a file.
- The presets have no chords (mc's Ctrl+X C, vim's `dd` and `gg`) and no counts; see
  [Key presets](#key-presets). eza's `is_bold` and the other styles of its file kinds are not
  used; see [Theme](#theme).
- A pane's directory history is not saved; only the visit counts behind Recent are.
- A pane's sort, filter and hidden-files choice are not saved in `state.json`; each session
  starts from `[panes]`.
- SFTP panes are not watched (press Ctrl+R) and have no git status or folder sizes. The checks
  right before an operation go by the remote path and what was listed (type, permission bits,
  owner, size, time), and a folder on the way can be swapped for a symlink in the instant
  between the last look and the call, which a client cannot close: so delete, rename and
  copying in are refused where other users can change a folder on the way (see
  [SFTP](#sftp)). Root, and another session of the same user, are not guarded against.
- A server has no trash and no undo: a remote delete is permanent, and a copy into, a new
  folder or a rename on a server is not undone by Ctrl+Z. Move to or from an SFTP pane or an
  archive, permissions, links, multi-rename, edit and opening with a program are refused there.
- Archives are read-only and Pack only makes new ones. 7-Zip archives are read through the
  7-Zip program; p7zip 16.02 has not been tested.
- `LS_COLORS` entries `ca`, `mh`, `do`, `rs`, `mi` and the like are not used.
- The owner in the status line is looked up in `/etc/passwd`. Release builds are made with
  `CGO_ENABLED=0` and read nothing else, so a user known only to LDAP, SSSD or NIS shows as the
  numeric uid.
- NFS, FUSE and other network mounts may not report changes made elsewhere; press Ctrl+R.
- While a copy runs, a listing of the destination may briefly show its `.twin-copy-*`
  temporary files.
- Icons in `auto` mode rely on environment variables. A tmux session re-attached from another
  terminal may keep them on; set `icons = "none"` there.
- Twin's window (`twin-gui`) lays right-to-left text out in the panes, the lines around them,
  the key bar, the viewer, quick view, the text fields and the values dialogs show, not in a
  sentence that names a file, and does not join Arabic letters; see [Limits of the window](#limits-of-the-window) for that and
  its other limits. In `twin-fm` right-to-left text is up to the terminal.

## Under the hood

Twin is written in Go with [Bubble Tea v2](https://github.com/charmbracelet/bubbletea), an
Elm-style Model-View-Update framework, [Lip Gloss v2](https://github.com/charmbracelet/lipgloss)
for styling and the text field from [Bubbles v2](https://github.com/charmbracelet/bubbles). The
whole state is one `model`; `Update` turns key presses and results into a new model; `View`
renders it. Anything that touches the disk runs in a command off the UI thread and reports back
with a message, so the interface does not freeze.

Each pane shows a directory of a *source* and reads its entries and files only through it. The
local filesystem, the trash, the results of a [find](#find-files), [archives](#archives) and
[SFTP](#sftp) hosts are sources. Changing files and opening them with other programs are kept
to the local filesystem, except copying out of an archive or a server, and, on a server,
copying in, new folders, rename and delete.

Dialogs are modals on a stack: the one on top gets every key press and paste until it closes,
so nothing reaches the panes or the dialog below it. A modal draws either a line in the status
bar or a panel in place of the active pane, so a question asked from the favorites list leaves
the list showing.

| File | Contents |
| --- | --- |
| `model.go` | The `model` state and the initial state |
| `actions.go` | The actions: every command with its title, help line, default keys and when it applies |
| `pane.go` | A pane: its listing, cursor, selection, navigation and quick search |
| `pane_view.go` | Drawing a pane: Full and Brief rows, columns, name truncation |
| `pane_header.go`, `pane_git.go` | The header and footer in the pane's border; the git status of a pane and its column |
| `git.go` | Reading `git status` safely, cached per repository |
| `folder_head.go`, `folder_branches.go` | Reading the `HEAD` of listed subfolders that are repositories, and showing it after their names |
| `owner.go` | The owner's and group's names for the status line and the info panel |
| `preview.go`, `preview_*.go`, `capped_exec.go` | The preview pipeline and its previewers: text, Markdown, hex, folders, git diff, images, PDF and media, archives |
| `panel.go`, `panel_info.go`, `panel_view.go` | Quick view and info: the panel in place of the inactive pane, what it reads and how it is drawn |
| `source.go` | Where a pane's entries come from, and the local filesystem |
| `update.go` | `Update`: results of commands, then keys to the modal on top, the actions or the pane |
| `modal.go` | The modal stack |
| `modal_confirm.go`, `modal_input.go` | Yes/no question and text prompt in the status bar |
| `modal_conflict.go` | The conflict dialog of a copy or move: overwrite, skip, rename, overwrite if older |
| `modal_favorites.go`, `modal_log.go`, `modal_preview.go` | Favorites, error log and file preview |
| `modal_palette.go`, `modal_help.go` | The command palette and the help screen |
| `commands.go` | Commands that do I/O and return a message |
| `msg.go` | The message types |
| `fs.go` | Local filesystem helpers: reading a directory, the copy/move plan, drives |
| `copy.go` | The copy engine: copying and moving a planned batch, placing files, free space, cleanup |
| `jobs.go`, `jobpaths.go` | The job manager: queue, progress, cancel; which paths two jobs share |
| `delete.go`, `mount.go` | The delete engine; telling mount points apart |
| `trash.go` | The freedesktop trash: finding the right trash, moving items into it |
| `trash_source.go`, `trash_browser.go` | The trash as a source, and restoring, deleting and emptying from it |
| `mouse.go` | The mouse: hit testing through the layout, clicks, double clicks, the wheel |
| `find.go`, `modal_find.go`, `search_source.go` | Find files: the search by fd, rg or a walk, its dialog, and the results as a source |
| `undo.go` | The undo stack and the jobs that put a move, a trash, a new folder or links back |
| `attrs.go`, `modal_chmod.go`, `modal_chown.go` | Changing permissions and owner, also recursively, and their dialogs |
| `links.go` | Making symlinks, relative symlinks and hard links |
| `rename.go` | Rename in place, and the job that undoes it |
| `multirename.go`, `modal_multirename.go` | Multi-rename: the rule, the plan and the job; the dialog |
| `watch.go` | Watching the panes' directories and reloading them when they change |
| `config.go` | Reading `config.toml`, applying its keys and watching it for changes |
| `keymaps.go` | The key presets (`mc`, `tc`, `vim`) and `type_to_search` |
| `eza_theme.go` | Reading eza's `theme.yml` for `[theme] eza` |
| `plugin.go`, `plugin_contract.go`, `plugin_reply.go`, `plugin_terminal.go` | Plugins: running the program, the JSON request and reply, the moves a reply asks for, terminal plugins |
| `state.go` | Saving and reading the state: favorites, visit counts and the right pane's directory |
| `history.go`, `modal_history.go` | Each pane's directory history, the visit counts behind Recent, the zoxide import; the history list |
| `view.go`, `styles.go` | Rendering and its styles |
| `utils.go` | Fuzzy matching, text wrapping and small helpers |

Copy and move are planned, resolved and only then executed. `planBatch` sorts a batch into clean
entries, conflicts and refused entries without touching anything; a conflict dialog asks about
each conflict; `transferFiles` runs the batch and re-checks the same safety rules. The batch
then runs as a job in the job manager, as a delete does.

The shortcut table above, the key bar, the help screen and the palette are generated from the actions in `actions.go`.
`docs_test.go` fails when the table is out of date, and
`go test ./internal/twin -run TestDocumentationShortcutTable -update` rewrites it. For development commands and CI see the
[README](README.md).
