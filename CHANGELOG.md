# Changelog

All notable changes to Twin are listed here, newest first. From 1.0.0 on the format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) (Added, Changed, Deprecated, Removed,
Fixed, Security) and the versions follow [Semantic Versioning](https://semver.org/); what stays
compatible in 1.x is written down under "Stability" in DOCUMENTATION.md. The GitHub release of
each tag also carries the list of merged pull requests, which goreleaser writes.

The versions before 1.0 are one per phase of the roadmap, so each entry is a summary.

## Unreleased

### Added

- `twin-gui`: Twin in a window of its own (Wayland or X11). It runs the same code as `twin-fm`,
  with the same keys, config file, state and plugins, and takes typed text in any layout, an
  input method's text, paste (Ctrl+Shift+V, Shift+Insert) and the mouse. See "The window
  (twin-gui)" in DOCUMENTATION.md.
- Programs that need a terminal (the editor, the shell, the command line, the user menu, `ssh`
  and `udisksctl` asking, terminal plugins) run from `twin-gui` in your terminal emulator:
  `[gui] terminal`, else `$TERMINAL`, else the first one found.
- Picture previews in `twin-gui` are drawn at the window's own resolution.
- With `[theme] mode = "auto"`, `twin-gui` follows the desktop's light or dark setting. `[gui]
  font`, `font_size` and `fallback_fonts` set its fonts.
- Files can be dragged out of `twin-gui` onto other applications, on Wayland: press an entry and
  move the pointer. A selected entry drags the selection. The files are offered as a copy only,
  as a list of file addresses and not as text, and Twin changes nothing for a drag. See "Dragging files out of the window" in
  DOCUMENTATION.md.
- `twin-gui` packages of its own: release archives, `.deb`, `.rpm` and the Nix flake's `twin-gui`,
  with a desktop entry.
- `twin-gui` reads Hebrew and Arabic names from the right: a name is laid out from the side of
  its first letter, with its digits, Latin words and brackets in their places, so a
  right-to-left name shows its extension at the left (`א.exe` is drawn as `exe.א`). It looks the
  same in its pane, in the status line, in a pane's header (each folder of the path, the branch
  and the tab labels by themselves), in quick view's and info's borders, in info's values and
  in the viewer's title. The viewer and quick view lay their documents out too: a Hebrew
  paragraph of a text file is flush right with its full stop at its left, every line it is
  wrapped into read from the right; source code, JSON and the diff of code read from the left
  with the Hebrew ordered inside the line; rendered Markdown by its headings, paragraphs,
  lists, quotes and table cells; the names of a folder's tree and of an archive's listing as
  in a pane. Text fields read the same way: a value from the side of its first letter, the
  cursor on the character it stands on, a prompt's value after the prompt and a dialog's
  flush right in its field; the command line and its history are shell text, read from the
  left. Dialogs show a name, a path, a host or a plugin's text as a value of its own the same
  way: the conflict dialog, the Multi-Rename table, the favorites and the history, the jobs
  panel's current entry, the plan of Synchronize Directories, the drive picker, the Connect
  dialog, the user menu, the palette and the help screen. `[gui] bidi = false` turns it off.
  In a sentence that names a file (a question, a notice, an error, the log) only each
  Hebrew or Arabic word is turned round where it stands, and Arabic letters are not joined
  yet. `twin-fm` is unchanged: there the terminal lays the text
  out.

### Changed

- The code moved to `internal/twin`, with the command in `cmd/twin-fm`: install with
  `go install github.com/meirka8/twin/cmd/twin-fm@latest` (the binary is `twin-fm`) and build with
  `go build ./cmd/twin-fm`. The old path `github.com/meirka8/twin` no longer holds a command.
- A plugin's `focus`, `select` and `goto` apply only if you have not pressed a key, clicked, turned
  the wheel or pasted in Twin since you started it; otherwise they are dropped, with a notice. They
  could redirect your next Move or Delete. A `goto` is also dropped when the cursor, the selection or
  the folder of either pane changed.
- No move of a plugin calls a pane back that is on its way to another folder, `reload` included.
- The moves of a terminal plugin are dropped when a pane they need is still loading after 5
  seconds, and so is any plugin's `goto` whose folder takes longer than that to list.
- An archive that finishes being read after its pane went elsewhere says so, instead of nothing.

### Fixed

- The half second in which Copy, Move, Delete and others refuse after a plugin moved the panes
  counts from the end of its moves: selecting thousands of entries could use it up. Such a select
  is also much faster.
- After a terminal plugin, a pane whose source does not answer no longer holds up the other's
  listing, and a pane whose `goto` could not be listed is read again.
- A `goto` dropped while its pane was under another tab no longer leaves that tab loading for ever.

## 1.0.0 - 2026-12-20

Phase 8, Ecosystem and 1.0.

### Added

- Key presets: `[keymap] preset` is `twin` (the default), `mc`, `tc` or `vim`, with
  `type_to_search` and the keys of `[keys]` over the preset. The vim preset moves with `hjkl`,
  `g`, `G`, Ctrl+D and Ctrl+U, and gives `d` (trash, always asking first), `r`, `v`, `o` and `q`
  to actions that ask or can be undone; `/` starts the quick search and no letter does. New
  actions for it and for any `[keys]`: Swap Panes, Parent, Quick Search, Cursor Down and Up,
  First and Last Entry, Half Page Down and Up, Open and Trash (Ask).
- `[theme] eza = true` (or a path) reads eza's `theme.yml`: file kinds, git states, sizes and
  punctuation map to Twin's colours, and `filenames` and `extensions` colour names. It goes under
  `[theme.colors]` and `LS_COLORS`.
- Plugins: `[[plugin]]` entries run a program as the action `plugin.NAME`, with a versioned JSON
  contract (plugin API 1). The program is opened and checked (a regular executable file, yours or
  root's, not writable by others) and run from that descriptor, with no shell, in a job with a
  timeout and limits. It gets the panes' folders, selection and targets on stdin and answers with
  a notice or an error and, optionally, moves of the interface: put the cursor on an entry,
  select entries, go to a folder, read a pane again. Each move applies only while the pane still
  shows what the request described and while you have not moved on or opened a dialog.
  Twin never changes a file on a plugin's say.
- Terminal plugins: `terminal = true` runs a plugin in Twin's terminal (a picker such as fzf),
  with the request on file descriptor 3 and the reply on 4.
- Packages: `.deb` and `.rpm` for amd64 and arm64 from the release workflow, a Nix flake (`nix run
  github:meirka8/twin`) and a man page (`man twin-fm`) generated from the actions registry and
  the flags.
- Speed: a folder of 100,000 entries reads and draws in about 70 ms on a warm cache (before,
  about 460 ms; Ryzen 9 3900X, tmpfs). The folder is read by file descriptor with `statx`, in
  parallel above 2,000 entries, and only the rows on screen are styled. A benchmark, counting
  gates in every test run and a wall-clock gate in CI (250 ms) keep it so.
- Demo GIFs in the README, recorded with vhs by a manual workflow.
- A documentation site at <https://meirka8.github.io/twin/>, built on GitHub Pages from
  DOCUMENTATION.md and the actions registry.
- Fuzz tests for the parsers of input Twin does not control: LS_COLORS, SSH targets and
  config, menu commands, archive names, git status, shell words and eza's theme.
- `renamedSettings`: a setting renamed in a later version still works, with a notice.
- A "Stability" section in DOCUMENTATION.md: the compatibility promise for 1.x.

### Changed

- The command and the packages are `twin-fm` (Debian ships an unrelated `twin`); the product
  is still Twin and the config and state folders are still `twin/`. The `tw` function calls
  `twin-fm`. `go install github.com/meirka8/twin@latest` installs a binary called `twin`.
- The module is `github.com/meirka8/twin`.
- The licence is MIT.
- A folder is listed with its identity taken when it is opened, so a folder swapped while it is
  read is reported and never shown under another's identity.

### Security

- Alt+D is Trash (Ask) and always asks: a terminal sends Alt+D as Esc and then d, so an Esc
  pressed just before a d could arrive as Alt+D and trash without a question. F8 and Delete
  still trash at once.
- Every program Twin starts in a browsed folder (openers, the editor, the user menu, Ctrl+O,
  the splits and plugins) gets only the absolute entries of `PATH`, so a program planted in the
  folder, or `.` or an empty entry in `PATH`, cannot stand in for one.
- Git also runs with only the absolute entries of `PATH`, and is itself found through them: with a
  relative entry such as `.`, the user's own git-lfs filter, which git runs through a shell in
  the browsed repository, could otherwise start a `git-lfs` program the repository holds.
- For half a second after a plugin moved a cursor, a selection or a pane, Copy, Move, Trash,
  Delete, Rename, Multi-Rename, Pack, Permissions, Owner, the user menu and every plugin action
  refuse and ask to press again, so a key pressed at that instant does not act on what the
  plugin chose.

## 0.9.0 - Virtual filesystems

- Archives as folders: zip, tar (gzip, bzip2, xz, zstd) and 7z (through 7-Zip) browse like
  directories; F5 extracts; Pack (Alt+F5) makes a new zip or tar.
- SFTP panes through the system `ssh` and `~/.ssh/config`: browse, copy in and out, make folders,
  rename and delete; the Connect dialog (Alt+S) with recent targets.
- A drive picker (Alt+F1 and Alt+F2) mounts, unmounts and powers off through `udisksctl`.

## 0.8.1 - 0.8.0 - Shell integration

- 0.8.1: Tab cycles through matches in command-line completion.
- 0.8.0: a command line (`:` and Alt+X) with path completion and a history file; Ctrl+O drops
  to the shell in the pane's folder; insert names and paths into the line with Alt+Enter and
  Ctrl+X; `twin-fm --cwd-file` and `--shell-init` for cd on exit; splits in tmux and zellij.

## 0.7.0 - Rich preview

- A preview pipeline under F3 and quick view: syntax highlighting, Markdown, JSON, hex,
  pictures (half blocks and the Kitty graphics protocol), PDF and media information through
  poppler and ffprobe, archive listings, folder trees with sizes and git diffs; cached and
  cancellable.

## 0.6.0

- Space counts the size of a folder; the folder's checked-out branch shows after its name.

## 0.5.0 - Commander power

- Selection by pattern, extension and range; sorting and filters; rename and multi-rename;
  F4 edit and Shift+F4 new file; directory history, favorites with frecency and zoxide import;
  tabs; quick view and the info panel; compare and synchronize directories; find files;
  chmod, chown and links; the F2 user menu; the mouse.

## 0.4.1 - 0.4.0 - Job engine and safety

- Copy, move and delete are jobs with a queue, progress, pause and cancel, and a jobs panel.
- A conflict dialog with side-by-side details; safe copy (temp files, no silent overwrite,
  verified cross-device moves); the freedesktop trash with a browser; undo (Ctrl+Z);
  auto-refresh of the panes; tree walks by file descriptor.
- 0.4.1: the same release; 0.4.0's CI failed on a flaky test and was never published.

## 0.3.0 - The look

- Themes (Catppuccin, Tokyo Night, Gruvbox, Nord, ANSI, mono) with light and dark modes, LS_COLORS,
  Nerd Font icons, responsive columns, a header with git branch and free space, a footer, a
  one-line key bar, the command palette (Ctrl+P) and the help screen (F1).

## 0.2.0 - Foundation

- Bubble Tea v2, a modal stack, panes over a `Source`, the actions registry, `config.toml` and
  `state.json` with live reload, golden-file UI tests, and the release procedure.

## 0.1.0 - Stabilize

- Every critical and high bug of the first audit fixed: Twin never copies a file onto itself or
  deletes `..`; errors show in a toast and a log (Alt+L); tests and CI.
