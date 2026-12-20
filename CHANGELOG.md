# Changelog

All notable changes to Twin are listed here, newest first. From 1.0.0 on the format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) (Added, Changed, Deprecated, Removed,
Fixed, Security) and the versions follow [Semantic Versioning](https://semver.org/); what stays
compatible in 1.x is written down under "Stability" in DOCUMENTATION.md. The GitHub release of
each tag also carries the list of merged pull requests, which goreleaser writes.

The versions before 1.0 are one per phase of the roadmap, so each entry is a summary.

## Unreleased

Phase 8, to be released as 1.0.0.

### Added

- Key presets: `[keymap] preset` is `twin` (the default), `mc`, `tc` or `vim`, with
  `type_to_search` and the keys of `[keys]` over the preset. The vim preset moves with hjkl, g,
  G, Ctrl+D and Ctrl+U.
- `[theme] eza = true` reads eza's `theme.yml`, under `[theme.colors]` and over the built-in theme.
- Plugins: `[[plugin]]` entries run a program as an action, with a versioned JSON contract
  (plugin API v1): the program gets the pane's folder and targets on stdin and answers with
  notices and moves of the interface (focus, select, go to, reload). Twin never does file
  operations on a plugin's say.
- Packages: `.deb` and `.rpm` from the release workflow, a Nix flake (`nix run
  github:meirka8/twin`), a man page (`man twin-fm`) generated from the actions registry.
- Speed: a folder of 100,000 entries reads and draws in under 100 ms on a warm cache; a
  benchmark and a CI gate (250 ms, and counting gates on the work done) keep it so.
- Demo GIFs in the README, recorded with vhs by a manual workflow.
- A documentation site built from DOCUMENTATION.md and the actions registry, on GitHub Pages.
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
