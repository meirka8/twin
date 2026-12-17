# Twin — Roadmap

Oct 4, 2026 · @Meir Kanevskiy

Twin is an orthodox two-pane commander at roughly mc-1995 feature level, wrapped in a clean Bubble Tea MVU codebase. The skeleton is good enough to build on; the file-operation layer is not yet safe to trust with real data. *(That was before Phase 0, which fixed every Critical and High bug in the table below.)*

## Where Twin stands today

**What works:** two panes with Tab switching; arrow/Home/End/PgUp/PgDn navigation; `..` parent entry with cursor restored on the way up; Insert to select; copy, move, delete, mkdir with a side-by-side conflict dialog (overwrite, skip, rename, overwrite if older); copy path to clipboard with an OSC 52 fallback; a plain-text preview (100 KB cap, binary detection); a favorites + mounted-drives popup with unmount; sync panes (Alt+I) and open-dir-in-other-pane (Alt+O); xdg-open on Enter; prefix-then-fuzzy quick search; a one-line F-key bar, a command palette (Ctrl+P, F9) and a help screen (F1).

**What's good about the architecture:**

- The file split by responsibility (model / update / commands / msg / fs / keys / view / styles) is clean and easy to navigate. *(since joined by pane, source, actions and one file per modal; `keys` became `actions`)*
- All I/O already lives in `tea.Cmd` closures that return messages, so the UI never blocks and there is a natural seam for a job engine.
- Keys go through a `KeyMap` with canonical Alt bindings plus F-key aliases, so remapping and presets are a small step away. *(now the actions registry in `actions.go`)*
- `focusPath` on reload is the right primitive for keeping the cursor where the user expects it.

**What will hurt as it grows:**

- Modal state is a chain of mutually exclusive booleans in one \~600-line `Update`. Every new dialog adds a branch and a chance to forget a guard (one is already missing; see below). *(✅ fixed: modal stack)*
- `pane` is a plain struct with no notion of a data source, so archives, SFTP, search results or a tree view would each need special cases. *(✅ fixed: pane component with a `Source`)*
- No config, no persistence (favorites vanish on exit), no tests, and `m.err` is set in many places but never rendered. *(✅ fixed: tests, error rendering, then a config file and saved favorites)*
- It's on Bubble Tea v1 while emitting a raw Kitty keyboard escape in `main.go`. Charm shipped v2 of Bubble Tea, Lip Gloss and Bubbles in February 2026 ([release notes](https://github.com/charmbracelet/bubbletea/releases)), and v2 handles keyboard enhancements, modifier events and OSC 52 natively. *(✅ fixed: on v2, escape removed)*
- DOCUMENTATION.md has drifted: it says Alt+I / Ctrl+I select files, but Alt+I is Sync Panes, Ctrl+I is indistinguishable from Tab in most terminals, and selection is actually Insert. *(✅ fixed: rewritten from `keys.go`, kept in sync by a test)*

## Fix first: bugs found reading the code

Four of these can destroy data today, so they come before any feature work. All were found by reading the source, not by running it; each deserves a regression test when fixed.

| Severity | Where | What happens | Fix |
| --- | --- | --- | --- |
| Critical · ✅ fixed | `fs.go` `copyFile` / `copyDir`, `update.go` Copy | **Copying with both panes on the same directory truncates the source.** Both panes start in `cwd`; F5 reports a conflict, `y` runs `copyFile(src, src)`, and `os.Create` truncates the file before `io.Copy` reads it. On a directory, every file underneath is zeroed. | Reject src == dst (and dest-inside-src) when planning the batch, before any I/O. |
| Critical · ✅ fixed | `update.go` Delete / Copy / Move, `fs.go` `readDirectory` | The synthetic `..` entry is a real target. The cursor sits on `..` (index 0) after every directory change, so Alt+D then `y` runs `os.RemoveAll` on the **parent directory**. Insert can also select `..`. Copy/move of `..` targets `filepath.Join(dest, "..")` (the *other pane's parent*), always conflicts, and `y` copies the whole parent tree there; with both panes in one directory, combined with the row above, it zeroes every file under the parent. | Mark `..` as a pseudo-entry (`IsParent bool`), exclude it from selection and from every operation's fallback-to-cursor. |
| Critical · ✅ fixed | `update.go` overwrite loop, `processOverwriteConflicts` | Pressing `y` (or `n`) on the first conflict calls `processOverwriteConflicts()` immediately, which force-copies **all remaining** conflicts. Answering `n` to file 1 silently overwrites files 2..N, while the prompt keeps asking about file 2 as if it were untouched. `overwriteAll` is set but never read. | Turn conflict resolution into an explicit queue: one decision per file, apply only decided items, then advance. |
| Critical · ✅ fixed | `commands.go` `copyFilesCmd` / `moveFilesCmd` | If any file conflicts, the command returns before copying anything; resolution only re-runs the conflicting files. Non-conflicting files in the batch are silently dropped. | Plan the whole batch first (conflicts + clean items), resolve, then execute everything. |
| High · ✅ fixed (modal stack) | `update.go` favorites branch + final delegation guard | The guard before `pane.update` omits `isFavoritesOpen`, so up/down/Home/End move both the popup and the pane, and `d`, `j`, `k` leak into quick search (`q` returns early and does not). Any unmatched key in the unmount / remove-favorite confirms also reaches the pane. | Replace the boolean chain with a modal stack whose top always consumes input. |
| High · ✅ fixed | `update.go` `directoryLoadedMsg`, `fs.go` `readDirectory` | Entering an unreadable directory (e.g. a root-owned `lost+found` on a `/run/media` drive) sets the path, gets `files == nil` and no `..`, and the error is not shown: the pane is stranded with no way up. | On load error keep the previous path and listing and surface the error; always offer a parent entry. |
| High · ✅ fixed | `commands.go` `moveFilesCmd` | `os.Rename` fails with EXDEV across filesystems, so moving to a USB drive (a featured use case) always errors. Renaming onto a non-empty dir also fails. | Fallback to copy + verify + delete on EXDEV; merge semantics for directories. |
| High · ✅ fixed | `fs.go` `copyDir` | Copying a directory into itself recurses forever. `DirEntry.IsDir()` is false for symlinks, so a link to a directory goes to `copyFile` and fails with "is a directory", leaving a partial copy; a link to a file becomes a full copy. mtimes are not preserved. | Reject dest-inside-source; copy symlinks as symlinks by default; preserve mode + mtime. |
| High · ✅ fixed | everywhere `m.err` is set | Errors are stored but never rendered, so a failed copy or delete looks like success. | Toast/notification area plus an error log (`Ctrl+L` or similar). |
| Medium · ✅ fixed | mkdir input, quick search | `len(msg.String()) == 1` counts bytes, so Hebrew, Russian or any non-ASCII letter is dropped; backspace slices bytes and can corrupt UTF-8. Paste is ignored. | Use `bubbles/textinput` for every text field; match on runes. |
| Medium · ✅ fixed | `fs.go` `readDirectory` | Symlinked directories are listed as files (`entry.IsDir()` is false for links), so Enter runs `xdg-open` instead of entering them. | `os.Stat` symlinks to resolve the target type; keep a `IsSymlink` flag for display. |
| Low · ✅ fixed | `main.go` | Kitty keyboard flags `15` are pushed by hand, but Bubble Tea v1 can't parse CSI-u. The push happens on the main screen before alt-screen is entered, and the kitty spec keeps separate flag stacks per screen, so it is likely a no-op; `os.Exit(1)` also skips the deferred pop. | Remove now; let Bubble Tea v2 negotiate keyboard enhancements. |
| Medium · ✅ fixed | `commands.go` `previewFileCmd` | `os.ReadFile` loads the whole file before the 100 KB check, so previewing a multi-GB file reads it all. The cut can land mid-rune. | Open, read the first N KB, trim to a rune boundary. |
| Low · ✅ fixed (status bar and preview earlier, pane names in 2.2) | `view.go` `statusBarView`, preview | `status[:availableWidth]` slices bytes and panics if the width goes negative on a tiny terminal; the preview's `contentLines[start:end]` panics the same way when `innerHeight` is negative. Long names are never truncated in panes. *(the path line is cut at its start with `truncateStart`, so its end stays visible; ✅ 2.2: names are cut in the middle with `truncateMiddle`)* | Width-aware truncation with an ellipsis (`ansi.Truncate`); clamp all computed dimensions at 0. |
| Low · ✅ fixed | `update.go` `fileDeletedMsg` | Cursor is adjusted against the old file list before the reload arrives. | Restore position by neighbouring path via `focusPath`. |
| Low · ✅ fixed | `commands.go`, `main.go` | Dead code: `deleteFileCmd` is unused; `tea.WithInput(os.Stdin)` is the default. | Remove. |

## Vision: the orthodox commander, modernized

Twin should be to mc what eza is to ls: the same mental model and muscle memory, with good defaults, rich information and zero required configuration.

**Where it sits.** The modern TUI file managers mostly abandoned the two-pane model: yazi, lf, ranger and nnn are single-pane or Miller-column browsers built for viewing and hopping. superfile is the closest Go/Bubble Tea relative and is polished, but it isn't built around the Norton workflow of "select here, act onto there". On the orthodox side, mc and far2l are faithful and capable but look and feel like 1998. The open gap is a two-pane commander with mc/TC power and starship/zellij-level polish.

**Design principles** (use these to settle arguments later):

1. **Beautiful with zero config.** True colour, Nerd Font icons and rounded borders out of the box; detect capabilities and degrade to 256/16 colours and ASCII glyphs automatically.
2. **Density with hierarchy.** Show more than mc (git state, size scale, relative age), but make the eye land on the name first. Colour encodes meaning, never decoration.
3. **Discoverable, never memorized.** Everything is reachable from a command palette and a which-key hint bar that changes when you hold a modifier. This answers your "remember the long flag sequence" complaint directly.
4. **Respect muscle memory.** mc/TC F-key layout by default (F3 view, F4 edit, F5 copy, F6 move, F7 mkdir, F8 delete, F10 quit, Ctrl+O shell, Ctrl+\\ hotlist). The default is a TC/mc hybrid: mc's F-keys, command line and Ctrl+O, plus TC's tabs (Ctrl+T new, Ctrl+W close, Ctrl+Tab cycle) and multi-rename on Ctrl+M. Strict mc, TC and vim presets stay available.
   **Terminal caveat:** Ctrl+M is the same byte as Enter and Ctrl+Tab is indistinguishable from Tab in legacy terminals (the same problem as Ctrl+I/Tab), so they only work with the Kitty keyboard protocol and each needs a legacy-safe fallback binding. Alt+F1/F2/F7 are commonly grabbed by GNOME/KDE.

**Key allocation, settled** (the first draft double-booked several keys; these are the decisions the phases below build on):

| Key | Claimed by | Decision |
| --- | --- | --- |
| F2 | key-bar "menu", rename in place, user menu | F2 = user menu (mc). Rename = Shift+F6 and Alt+R. No pull-down menu: the palette replaces mc's F9 menu |
| F9 | command palette, today's Copy Path | Palette on F9 and Ctrl+P. Copy Path drops F9 and keeps Alt+P |
| Ctrl+L | error log, info panel | Info panel = Ctrl+L (mc). The error log stays on Alt+L |
| Ctrl+M | multi-rename | Kitty only. Fallback: Rename with two or more files selected opens multi-rename; also in the palette (Alt+M is Move) |
| Ctrl+Tab | cycle tabs | Ctrl+Tab / Ctrl+Shift+Tab on Kitty; fallback Alt+PgDn / Alt+PgUp (Alt+. is the hidden-files toggle). No binding uses Alt with a shifted symbol, which layouts report differently |

**Typing keys.** `+`, `-`, `*` and Space are commands (select group, unselect group, invert, select with size) but also text. `runKey` runs their action only while the quick search is empty; once it has text, they type. `config.actions` accepts these keys and DOCUMENTATION.md says so. Typing still goes to quick search through Phase 4.

5. **Never block, never lose data.** Every operation is a cancellable background job with progress. Delete goes to trash by default. Rename, move and trash are undoable.
6. **The shell is a first-class citizen.** mc's command line and Ctrl+O subshell are its most underrated features and most modern managers dropped them. Twin keeps them and makes them smarter.
7. **Fast on huge directories.** Stream listings, render only the viewport, compute sizes and git status lazily in the background.

## Target look for v1.0

The v1.0 screen keeps mc's layout (two panes, command line, F-key bar) and adds a starship-style header, eza-style columns, a job strip and a live hint bar.

```text
╭─ ~/src/twin   main ↑1 ●3 ─────────────╮╭─ /mnt/usb/backup ─────── 41G free ─╮
│ ⌕ .go                                 ││                                    │
│   ..                                  ││   ..                               │
│ ▸ .github/                   -     2d ││ ▸ photos/              12G    3mo  │
│ ▸ cmd/                  M    -     1h ││ ▸ twin-2025/           88M    1y   │
│▌▸ internal/             ●    -     5m ││   notes.md              4K    2w   │
│   commands.go           M   12K    5m ││                                    │
│ ✓ fs.go                      4K    2d ││                                    │
│ ✓ update.go             M   21K    1h ││                                    │
│   go.mod                     1K    3w ││                                    │
╰─ 2 selected · 25K ─────── 9 items ────╯╰─────────────────────── 4 items ────╯
 ⟳ copy 3 → /mnt/usb/backup  ━━━━━━━━━━━━╺━━━━━━━━  58%  42 MB/s  12s left
 ~/src/twin ❯ go build ./... █
 F1 help  F2 menu  F3 view  F4 edit  F5 copy  F6 move  F7 mkdir  F8 trash  F10 quit
```

Reading it top to bottom:

- **Pane header** = breadcrumb path, git branch with ahead/behind and dirty count, free space for mount points. Path segments collapse (`~/s/twin`) when narrow.
- **Filter line** (`⌕ .go`) appears only while a quick filter is active; quick *search* stays cursor-jumping like mc.
- **Columns** = icon, name, git status, size (coloured on a scale), relative age (fresher = brighter). Columns drop off right-to-left as width shrinks: age, size, git.
- **Footer** = selection count and total size, item count; in a git repo, staged/unstaged totals.
- **Job strip** = one line per running operation, collapsible; disappears when idle.
- **Command line** = mc-style, always present, runs in the active pane's directory.
- **Key bar** = F-keys by default; holding Alt or Ctrl swaps it to that layer (your removed `ModifierState` idea, made possible by key-release events in Bubble Tea v2 on Kitty-protocol terminals).

## Roadmap in nine phases

Phases 0 and 1 are sequential and unglamorous; they make everything after them cheap. From Phase 4 on, preview, shell and VFS work can run in parallel.

### Phase 0 — Stabilize (v0.1)

Goal: Twin never loses a file and never fails silently.

- [x] Fix every Critical/High item in the bug table above.
- [x] Render errors: a toast line that fades, plus a scrollable message log (Alt+L).
- [x] Extract a pure `planBatch(sources, dest) → {clean, conflicts, rejected}` so the safety rules (`..`, src == dst, dest-inside-src) live in one testable place, not in `Update`.
- [x] `fs_test.go` with `t.TempDir()` covering copy, move, delete, conflicts, `..`, same-directory copy, symlinks, dir-into-itself, unreadable dirs, cross-device (via a tmpfs mount in CI where possible). *(cross-device is simulated by failing rename with EXDEV; `TestMoveAcrossRealDevices` runs a real one when `TWIN_XDEV_DIR` points at another filesystem, for the CI tmpfs)*
- [x] Model-level tests that drive `Update` with key messages and run the returned commands: two of the Critical bugs live in `update.go`, which `fs_test.go` alone can't catch.
- [x] CI: `go vet`, `gofmt`, `golangci-lint`, tests on every push. *(`.github/workflows/ci.yml`; tests run with `-race` and `TWIN_XDEV_DIR` on a tmpfs, so the real cross-device move runs too, and the job fails if it skips)*
- [x] Rewrite DOCUMENTATION.md from `keys.go` (later: generate it). *(the shortcut table is now generated from the actions registry: `docs_test.go` fails when it is out of date, and `go test -run TestDocumentationShortcutTable -update` rewrites it)*

Exit: all fs and model tests green; deleting `..` and copying a file onto itself are impossible.

### Phase 1 — Foundation (v0.2)

Goal: an architecture that can absorb fifty features without `Update` becoming 3,000 lines.

- [x] **Migrate to Bubble Tea v2 + Lip Gloss v2 + Bubbles v2** (`charm.land/...`). Gains: native keyboard enhancements and key-release events, split mouse messages, declarative alt-screen, built-in OSC 52, faster renderer. Drop the hand-rolled Kitty escape. *(the view also asks for alternate keys, so Alt/Ctrl shortcuts work in a Hebrew or Russian layout on Kitty-protocol terminals; the OSC 52 clipboard fallback goes through Bubble Tea)*
- [x] **Modal stack** replacing the boolean chain: `[]Modal` where each modal implements `Update/View` and the top one owns input. Dialogs become small files (`modal_confirm.go`, `modal_input.go`, `modal_conflict.go`). *(modals are values; each draws a status-bar line or a box in place of the active pane, so a confirm over the favorites keeps the list visible. Also `modal_favorites.go`, `modal_log.go`, `modal_preview.go`)*
- [x] **Pane as a component** with a `Source` interface (`List`, `Stat`, `Open`, `Ops`): local FS first, later archives, SFTP, search results, "panelize" lists. This is the single most important abstraction. *(`pane.go` and `source.go`. The interface is `List`, `Parent`, `Open`: a source supplies raw entries, and the pane sorts them and adds `..`, so Phase 4's sort modes live in one place. `Stat` and `Ops` are left for the sources that need them: copy, move, delete, mkdir, xdg-open and favorites are refused outside the local filesystem, so a path of another source never reaches `os`. Tests run a pane on an in-memory read-only source)*
- [x] **Actions registry**: every command is a named action (`copy`, `toggle_hidden`, ...) with title, default keys and an enabled-predicate. Keymaps, the hint bar, the help screen and the command palette are all generated from it. *(`actions.go`: each action also has a help line and a run function. The keymap, the hint bar and the shortcut table in DOCUMENTATION.md are generated from it; the help screen and the palette will be when they exist. F-key aliases are simply more keys, and a dialog is one registry line, `opens(someModal{})`. Navigation keys and the keys inside dialogs stay with the pane and the modals until a keymap preset needs to rebind them)*
- [x] **Config** at `$XDG_CONFIG_HOME/twin/config.toml` (keymap preset, theme, columns, opener rules, custom commands); **state** at `$XDG_STATE_HOME/twin/` (favorites, history, last dirs). Hot reload. *(`config.go` and `state.go`. So far the config has only `[keys]`: it gives an action, by its name in DOCUMENTATION.md's shortcut table, the keys it lists, in any case and modifier order. Keymap presets, theme, columns, opener rules and custom commands get their sections with those features. A mistake is reported and leaves the keys as they were, and Twin checks the file every two seconds. The state, `state.json`, keeps the favorites, saved as they change, and the right pane's directory, saved on quit or when the terminal closes: the left pane starts in the working directory and the right one where it was. A save changes only what this session changed, so two Twins keep each other's changes. History comes with Phase 4's directory history)*
- [x] `bubbles/textinput` for every text field (Unicode, paste, cursor movement). *(mkdir and quick search; quick search takes typed text, Backspace and pastes only, so arrows keep moving the cursor in the pane)*
- [x] Golden-file UI tests with `teatest`. *(plain-text frames cut to the terminal in `golden_test.go`, on `fixtureFS` built on the shared `memSource`, plus one ANSI startup frame and three teatest flows in `e2e_test.go`; `go test ./... -update` regenerates them. `TestRenderFitsTheTerminal` caught the hint bar drawn ~180 cells wide at any size: it now keeps the hints that fit, and tiny terminals drop the hint bar, then the status bar)*
- [x] **Harden the panes** before anything watches the disk: the cursor stays on the same path across a reload, stale listings are dropped, results go to the pane that asked, and `readDirectory` reports errors instead of logging over the screen (see the defects list in the plan below). *(branch `harden-panes`. Beyond the plan: every listing is numbered per pane, and results carry pane, source and directory; a pane whose directory vanishes after an operation goes up to the nearest ancestor with a message; selection stores each file's identity (`fileID`: device, inode, birth time) and drops a file that was replaced, with a report; delete, copy and move re-check identity right before acting and refuse a changed file; MkDir refuses `/`, `.` and `..`; partial listings are shown with an error. Left open: the destination side of copy and move, planned in 3.1)*
- [x] **Release procedure**: every phase ends with a semver tag on `main` (`v0.1.0` for Phase 0, `v0.2.0` for this one; fixes in between get patch tags). Pushing a `v*` tag runs a release workflow: the CI checks, then goreleaser builds Linux amd64 and arm64 binaries with the version embedded (`twin --version`) and publishes a GitHub release with notes from the merged PRs. The steps are written down in CLAUDE.md. *(`v0.1.0` was tagged by hand on the Phase 0 merge, `2512c92`, before the workflow existed; `v0.2.0` was the first release through the workflow, with linux/amd64 and arm64 archives whose binary prints `twin v0.2.0`)*

Exit: adding a dialog touches one new file and one registry line, and pushing a tag publishes a release.

### Phase 2 — The look (v0.3)

Goal: the "eza moment". First screenshot people want to share.

- [x] Theme system built on semantic tokens (`accent`, `dir`, `exec`, `symlink`, `git.modified`...). Ship Catppuccin, Tokyo Night, Gruvbox, Nord; auto light/dark via OSC 11 background query. *(`theme.go`, `styles.go`. Each of the four themes has a dark and a light mode, and there are an `ansi` theme (the terminal's 16 colours) and a `mono` theme (reverse video, bold, underline, a double border on the active pane). `[theme]` takes `name`, `mode` and `[theme.colors]` overrides, applied live. A 16-colour terminal gets the ansi theme and a colourless one mono, both without `[theme.colors]`, with a log note. On the cursor row a name keeps its colour only at a 3:1 contrast, otherwise it takes `cursor.fg`. Styles are a struct in `m.styles`, no longer globals. Left open: `git.ignored` is defined but not drawn. The git tokens are drawn since 2.6, the size and age tokens by the columns and `symlink.broken` by `file.BrokenLink` since 2.2. The `LS_COLORS` reading and eza's theme import are the next two items and Phase 8)*
- [x] Read `LS_COLORS` so Twin can match the user's existing `ls` colours, opt-in (`[theme] ls_colors`), off by default. *(eza's `theme.yml` moves to Phase 8.) (`lscolors.go`. Names take the colours of the file types `fi di ln or pi so bd cd su sg ex tw ow st` and of `*suffix` entries, with GNU ls's precedence: the last matching suffix wins, case matters only between entries that differ by case alone with different colours, and an empty or `0` value of `ex su sg tw ow st or` falls through to the next rule. A type missing from LS_COLORS keeps the theme's colour, rather than ls's built-in default. A selected entry keeps the theme's colour; on the cursor an LS colour stays at 3:1 contrast, otherwise `cursor.fg`, and only bold carries over. Mono ignores it; bad entries are skipped silently; it applies live. Left open: `ca`, `mh`, `do`, `rs`, `mi` and the other keys are not used)*
- [x] Nerd Font icons by file type with automatic ASCII fallback (config flag + heuristic). *(`icons.go`. `[view] icons = "auto" | "nerd" | "none"`. `auto` is on for kitty, WezTerm and Ghostty, detected from `TERM`, `TERM_PROGRAM`, `KITTY_WINDOW_ID`, `WEZTERM_PANE` and `GHOSTTY_RESOURCES_DIR`, so tmux sessions started inside them count; `none` is the ASCII mode. Icons go by kind, whole name, stem, extension and the execute bit. An icon takes 2 cells and columns drop for the name, never for the icon. Left open: auto-detection reads environment variables only, so a re-attached tmux may keep icons on (set `none`); the glyph width is assumed to be one cell, as the Nerd Font symbols are drawn)*
- [x] Responsive columns: name, git status, size (heat-scaled colour), relative mtime (age gradient), permissions in full mode. Brief (multi-column names) and Full modes like mc's Alt+T. *(partly done in 2.2, branch `columns`: Full mode shows name, size (K/M/G, 1024 units, 4 cells, `-` for directories), relative age (`now`, `5m`, `3h`, `2d`, `3w`, `3mo`, `1y`, coloured by freshness) and permissions as `ls -l`; Brief mode shows names in 1 to 3 columns of at least 16 cells, down then across. Alt+T (`listing_mode`) toggles the active pane; `[view] mode` and `columns` set the start. Columns drop right to left: permissions, age, size. The git column came in 2.6, branch `header-footer`: `?` untracked, `●` staged, `M` modified, `U` conflicted, folders show the strongest mark below, only inside a repository, and it drops last. Left open: the size is not heat-scaled by a colour gradient, and mc's other Alt+T layouts are not built)*
- [x] Starship-style pane header: collapsible breadcrumb, git branch, ahead/behind, dirty count, free space on mounts. *(`pane_header.go`, `pane_git.go`. The header is the pane's top border: the path with home as `~`, the branch (or short commit) with `↑ahead ↓behind ●changed`, and `NNG free` from the optional `spaceReporter` of a source. As the pane narrows: folders shrink to a letter, free space goes, the path loses its start down to 12 cells, the git counts go, the branch goes, the path is cut. Free space shows for every local directory, not only mount points. `[view] git = false` turns git off live. Git runs only on local directories and only through the safe policy of `git.go`; a failure is logged once per repository)*
- [x] Footer: selection count + total size, item count; mini status line for the cursor entry (size, owner, mtime, symlink target). *(The footer is the bottom border: `N selected · size` (files only) and `N items`, the count dropping first. The status line reads `name | permissions | owner | size | mtime | → target`; the size is left out for folders and links. Left open: staged/unstaged totals in the footer; owners known only to LDAP, SSSD or NIS show as a uid in release builds, which are built without cgo)*
- [x] One-line F-key bar replaces the three-line Alt bar. Command palette (Ctrl+P / F9) with fuzzy match over every action, and a help screen (F1) generated from the registry. *(`modal_palette.go`, `modal_help.go`, `keyBarView` in `view.go`. The bar shows only bound F1-F12 keys with the action's title, dims actions that cannot run, shares the width and on a narrow terminal keeps the first actions (Quit, Help, Palette). The palette matches title, name and help with `sahilm/fuzzy`, shows keys, explains a dimmed action on Enter (`needs`) and replaces mc's F9 menu; the help screen is generated from the actions and `paneKeys`. Copy Path left F9 and shows a `Copied <path>` notice (`m.notify`, not logged). The modifier layer is dropped: it needs the report-all-keys mode, which puts text input and keyboard-layout handling at risk. Left open: GNOME Terminal may take F1, and the palette reaches Help)*
- [ ] Proper truncation everywhere (middle-ellipsis for names: `very-long…name.go`). *(partly done in 2.2: pane names are cut in the middle by `truncateMiddle`, keeping an extension of up to 8 cells; paths are cut at the start. Other places that draw names are not checked yet)*

Exit: looks right in Kitty, Ghostty, WezTerm, Alacritty, GNOME Terminal and a plain 16-colour tty.

### Phase 3 — Job engine and safety (v0.4)

Goal: TC-grade file operations.

- [x] Job manager: queue, concurrency limit, progress (bytes, files, throughput, ETA), pause/cancel, background (job strip + a jobs panel). *(✅ job strip and panel done in branch `job-ui`, 3.4, see first PRs 24. `jobs.go`, branch `job-engine`. Copy, move and delete are jobs; `[jobs] concurrency` (1 to 16, default 2) applies live; a job waits for an earlier unfinished one that touches the same path, one inside it or one containing it, also through symlinks, bind mounts and hard links, and starts in order otherwise. Progress is one status-bar line (`copy 3/10 → dir 58% 42 MB/s`); pause, resume, cancel and a held job exist in the manager but have no key until the job strip and the jobs panel, which are 3.4. Quit with jobs active asks `N jobs running, M queued: quit and cancel them?`; SIGHUP and SIGTERM cancel without asking and wait up to 5 s. Beyond the plan: delete is fd-relative, cancellable between entries and never enters a mount point, and copy and move skip mount points like `cp -x`. Left open: the strip and panel UI (3.4); kernels before 5.8 cannot tell a bind mount of the same filesystem, and btrfs subvolumes may be refused there)*
- [x] Plan → resolve → execute pipeline: scan the whole batch, show one conflict dialog with side-by-side size/date and options TC users expect: overwrite, skip, rename, overwrite-if-older, apply-to-all. *(branch `conflict-dialog`, 3.5. The dialog replaces the source pane and shows both sides with size, age and date, "newer" and "larger" marked; `o` overwrite (merge for folders), `s`/`n`/Enter skip, `r` rename with an automatic `name (1).ext` that keeps `.tar.gz` together, `u` overwrite if older. Apply to all is a box on Tab, not a capital letter, so Caps Lock never overwrites everything; it never crosses files and folders and stops at what it can't answer. Beyond the plan: a key guard ignores keys until 0.5 s of quiet and spaces answers 0.2 s apart; a renamed item is only created, and an overwrite or merge is refused if the destination changed at all since the plan. Left open: no preview of the two files in the dialog, no per-folder rename of a merge)*
- [x] Copy engine: cancellable and chunked, with a progress counter; cancel removes the temp file; clean files are placed with `RENAME_NOREPLACE` (`unix.Renameat2`), so a file that appears between plan and execute is never overwritten silently; free space is checked before a copy starts; quitting with jobs running asks, cancels and waits a bounded time for cleanup (the same on SIGHUP). *(`copy.go`, branch `copy-engine`. A `progress` interface carries the counts and a pause point for the job engine (3.3); there is no progress display or cancel key yet. Beyond the plan: an approved overwrite target is re-checked by identity, a merge entry that is its own source is refused, a cross-filesystem move fsyncs each file and removes sources only at the end of the batch and only if source and copy are unchanged, FAT/exFAT/FUSE are compared by size and time, and quit (q, SIGHUP, SIGTERM) cancels and waits up to 5 s. Left open: entries inside an approved merge get no per-entry identity check beyond the same-file check; a partial copy on FAT whose inode changed may stay after a failed item; a hung device past the 5 s wait may leave a `.twin-copy-*` file, which stderr reports; quitting asks since the job engine, 3.3)*
- [ ] Cross-device move, symlink handling options, preserve mode/mtime/ownership where permitted, optional checksum verify. *(partly done: cross-device move and mode/mtime preservation are complete, since PR 3 and hardened in 3.1 with per-file fsync, a verified source removal and FAT handling, with symlinks always copied as links; symlink options, ownership and checksum verify are open)*
- [ ] Trash via the freedesktop spec (F8 trashes, Shift+F8 deletes permanently); trash always renames, never copies across devices, and asks to delete permanently when a mount has no usable trash directory. Trash browser as a `Source` (restore on Alt+Z, empty trash confirmed). *(partly done: F8, Alt+D and Delete trash as a job and Shift+F8 or Shift+Delete deletes permanently, see first PRs 23; the trash browser is 3.8 and still open)*
- [x] Undo stack for rename, move, trash, mkdir. *(✅ move, trash and mkdir done in branch `undo`, 3.9, see first PRs 25. `undo.go`, Ctrl+Z. Rename joins in 4.4, which pushes an `undoMove` of its own. Differs from the plan: a copy is not undoable. Left open: files a move overwrote and folders it merged cannot be undone, and the prompt says so)*
- [x] `fsnotify` auto-refresh of visible panes. *(`watch.go`, branch `fsnotify`. One watcher for both panes, not recursive; a reload 200 ms after changes settle and at most once a second in a burst, the git status at most every 5 s in a burst and always once it settles; Ctrl+R rereads the active pane and its git status; `[view] watch` turns it off live; a failure, including the inotify limit, is reported once. Beyond the plan: a selection whose files all changed or vanished makes copy, move and delete refuse instead of acting on the cursor entry, a replaced directory is treated as a new one, and the delete prompt names folders. Left open: NFS and FUSE may not report remote changes, no recursive watching, and the destination listing may briefly show `.twin-copy-*` files during a copy)*

Exit: copying 50 GB to a USB stick shows progress, can be cancelled, and leaves nothing half-written.

### Phase 4 — Commander power (v0.5)

Goal: functional parity with what you reach for daily in mc and Total Commander.

- [ ] Selection: by pattern (mc `+`, `-`, `*`), by extension, invert, select same as other pane, Shift+arrows range.
- [ ] Sorting (name, ext, size, mtime, natural, reverse, dirs-first) and filters (hidden toggle, glob filter).
- [ ] Rename in place (Shift+F6 / Alt+R); **multi-rename tool** (TC Ctrl+M) with patterns, regex, counters, case and a live before/after preview. It opens as a modal over the panes and adds nothing to the main screen.
- [ ] F4 edit and Shift+F4 new file via `$EDITOR` using `tea.ExecProcess`; opener rules by MIME/extension.
- [ ] Directory history per pane (Alt+Left/Right), hotlist (Ctrl+\\) with frecency and optional zoxide import, persistent favorites. *(favorites are saved since Phase 1)*
- [ ] Tabs per pane (TC Ctrl+T) with names restored across sessions. The tab strip folds into the pane header and only appears once a pane has two or more tabs, so the default screen stays as clean as today.
- [ ] Quick view (Ctrl+Q): the inactive pane previews whatever the active cursor is on. Info panel (Ctrl+L) with dir size, filesystem, owner.
- [ ] Directory size on Space (mc/TC behaviour): a cancellable read-only walk tied to the pane (cancelled on navigation); hard links counted once, symlinks not followed, one filesystem.
- [ ] Compare directories and **synchronize dirs** (TC's killer feature): diff by name/size/date/content with an action plan.
- [ ] Find files (Alt+F7) via `fd`/`rg` when installed, results as a virtual panel you can operate on (mc "panelize"). Search results are a local-backed source: usable as the source of copy, view, edit and trash, never as a destination, and a batch with duplicate names is refused.
- [ ] chmod/chown, symlink/hardlink creation, user menu (F2) of custom commands from config with `%f`, `%s`, `%d` macros.
- [ ] Mouse: click, double-click, wheel, click column header to sort.

Phase 4 is about as much work as Phases 1 to 3 together; it is split into fifteen branches below.

Exit: a week of daily use without opening mc.

### Phase 5 — Rich preview (v0.6)

- [ ] Syntax highlighting (chroma), Markdown (glamour), pretty JSON/YAML, hex view for binaries.
- [ ] Images via Kitty graphics / Sixel with half-block fallback; PDF via `pdftotext`; archive listings; media metadata.
- [ ] Directory preview: tree + size breakdown; git diff for modified files.
- [ ] Streamed, cached, cancellable previews so scrolling a big dir stays instant.

### Phase 6 — Shell integration (v0.7)

- [ ] mc-style command line with path completion and history (atuin import optional). Settle first where typing goes: today it goes to quick search, and a command line competes for the same keys.
- [ ] Ctrl+O drops to `$SHELL` in the active pane's dir; on return, both panes resync.
- [ ] Insert cursor name / selection / other pane path into the command line (mc Alt+Enter, Ctrl+X P).
- [ ] cd-on-exit shell wrapper (`tw` function for bash/zsh/fish) so quitting leaves you in the last directory.
- [ ] Optional zellij/tmux awareness: open a file or a shell in a new multiplexer pane instead of suspending Twin.

### Phase 7 — Virtual filesystems (v0.8)

- [ ] Archives as directories (zip, tar.\*, 7z): browse, extract with F5, create with a pack dialog.
- [ ] SFTP/SSH panel (mc shell link), honouring `~/.ssh/config` hosts.
- [ ] Drives panel upgrade: `udisksctl` mount/unmount/power-off without root; Alt+F1/F2 drive picker per pane.

### Phase 8 — Ecosystem and 1.0

- [ ] Keymap presets (mc, Total Commander, vim) and eza's `theme.yml` import.
- [ ] Plugin hook: external commands with a JSON contract first; embedded Lua later only if demand is real.
- [ ] Packaging on top of the Phase 1 release workflow: AUR, Homebrew, Nix, .deb/.rpm.
- [ ] README demos recorded with `vhs`; docs site generated from the actions registry.
- [ ] Performance pass: 100k-entry directory under 100 ms to first paint.

## Plan for Phases 1–4

Settled by the architect, 2026-12-16. Each branch is one PR. Engineer: tui = `tui-engineer`, core = `core-engineer`, rel = `release-engineer`. SA = `safety-auditor` reviews (every branch also gets `go-reviewer` and `qa-driver`).

**Phase 1 (v0.2)**

| # | Branch | Goal | Engineer | SA |
| --- | --- | --- | --- | --- |
| 1.1 | `refactor-results` | Result messages get an `apply(*model) tea.Cmd` next to their command, so `Update` only routes keys, pastes, resizes and modals. `m.resize` and a layout struct size the panes from the visible bars; `pane.listRows()` replaces `height-2`; `configMsg` carries the whole config, held as `m.cfg`. No behaviour change | tui | no |
| 1.2 | `harden-panes` | Cursor kept by path on reload; per-pane load numbers drop stale results; results carry a pane id; delete focuses the nearest surviving neighbour; `readDirectory` returns errors and skips vanished entries; `..` takes the parent's mtime; full octal unescape of `/proc/mounts`; drives refresh when favorites open. A regression test each | core | yes |
| 1.3 | `golden-tests` | `teatest/v2` and `x/exp/golden`; `docs_test.go` reuses the `-update` flag. Snapshots: startup, 20x5 without a panic, favorites, log, conflict prompt, preview, long names | tui | no |
| 1.4 | `release` | `.goreleaser.yaml`; `release.yml` on `v*` calls `ci.yml`; linux amd64 and arm64; `main.version` by ldflags with a `debug.ReadBuildInfo` fallback; `--version`; a "Releasing" section in CLAUDE.md; a goreleaser snapshot passes | rel | no |

**Phase 2 (v0.3)**

| # | Branch | Goal | Engineer | SA |
| --- | --- | --- | --- | --- |
| 2.1 | `theme` | `theme.go` with semantic tokens; `m.styles` built from the theme; Catppuccin, Tokyo Night, Gruvbox, Nord in dark and light; background query picks dark or light; an ANSI-16 theme; `[theme]` `name`, `mode`, `colors`; a golden per theme | tui | no |
| 2.2 | `columns` | Split `pane_view.go`; `truncateMiddle`; size heat scale, relative age gradient, permissions in Full; columns drop right to left; Alt+T Brief/Full; `[view]` `mode`, `columns`; goldens at three widths and for Hebrew, CJK and emoji | tui | no |
| 2.3 | `icons` | `icons.go`; `[view] icons = auto \| nerd \| none` (auto is on for Kitty, WezTerm, Ghostty) | tui | no |
| 2.4 | `ls-colors` | `lscolors.go`; `[theme] ls_colors`, opt-in | tui | no |
| 2.5 | `git-status` | (data layer done in PR #52; the pane display comes with 2.6) `git.go`: `git status --porcelain=v2 -z --branch` through a stubbable `runGit`, 2 s timeout, cached per repo root, refreshed on reload; local only | core | no |
| 2.6 | `header-footer` | Breadcrumb collapse, git branch/ahead/behind/dirty, free space (optional `spaceReporter` on a source); footer selection count and size; cursor status line with owner and symlink target | tui | no |
| 2.7 | `palette-help-keybar` | `modal_palette.go` (`sahilm/fuzzy`); `modal_help.go` from the registry and `paneKeys`; the one-line F-key bar (modifier layers dropped); Copy Path off F9 | tui | no |

**Phase 3 (v0.4)**

| # | Branch | Goal | Engineer | SA |
| --- | --- | --- | --- | --- |
| 3.1 | `copy-engine` | Context and progress counter through `copyFile`/`copyDir`/`transferFiles`; chunked copy; cancel removes the temp file; fsync before the replacing rename; `RENAME_NOREPLACE` for clean files; free-space pre-check. Must fix, found by the auditor in 1.2: a clean destination that appears while the conflict dialog is open is overwritten, and so is an approved overwrite target replaced before execution; use `RENAME_NOREPLACE` plus a destination `fileID` check. Tests: cancel mid-file, plan-to-run race, full destination, real cross-device Also, found by QA in 2.7: copying a directory that holds an unreadable entry fails partway and leaves a partial tree at the destination; cleanup on failure belongs to the engine. *(✅ done, see first PRs 19: a copy now keeps what it completed and logs the files it did not copy, rather than removing the partial tree)* | core | yes |
| 3.2 | `fsnotify` | `watch.go`; 200 ms debounce, at most one reload a second in a burst; Ctrl+R rereads; a watcher failure is reported once *(✅ done, see first PRs 20)* | core | no |
| 3.3 | `job-engine` | `jobs.go`: queue, `[jobs] concurrency = 2`, progress at 10 Hz, pause, cancel; copy, move and delete run as jobs; quit with jobs running asks, cancels and waits a bounded time, also on SIGHUP *(✅ done, see first PRs 21)* | core | yes |
| 3.4 | `job-ui` | Job strip in the layout; `modal_jobs.go` on Alt+J with pause and cancel; throughput and ETA *(✅ done, see first PRs 24)* | tui | no |
| 3.5 | `conflict-dialog` | Side-by-side size and date; overwrite, skip, rename (automatic `name (1).ext` or typed), overwrite-if-older, apply to all *(✅ done, see first PRs 22)* | tui | yes |
| 3.6 | `trash` | `trash.go`, freedesktop: home trash, per-mount `.Trash/$uid` (sticky, not a symlink) or `.Trash-$uid`, `.trashinfo` created with `O_EXCL` before the rename, percent-encoding; F8 trashes, Shift+F8 deletes permanently *(✅ done, see first PRs 23)* | core | yes |
| 3.7 | `copy-options` | `[copy] symlinks = link \| follow` (cycle detection by device and inode), `preserve_owner`, `verify` (sha256). Last of Phase 3 | core | yes |
| 3.8 | `trash-browser` | `trashSource`; restore on Alt+Z; copy out on F5; empty trash confirmed; Trash in the favorites | core | yes |
| 3.9 | `undo` | `undo.go`: inverse stack for move, trash and mkdir (rename joins in 4.4); inverses re-checked with `NOREPLACE`; cross-device undo is a new job; per-file results in `fileOperationMsg`; `m.notify()` info toasts; Ctrl+Z *(✅ done, see first PRs 25)* | core | yes |

**Phase 4 (v0.5)**

| # | Branch | Goal | Engineer | SA |
| --- | --- | --- | --- | --- |
| 4.1 | `selection` | `+`, `-`, `*` select group, unselect group, invert; Shift+Up/Down range. Known issue to fix here: quick-search text stays in the status bar after the matching file is moved away | tui | no |
| 4.2 | `sort-filter` | Pure `sortFiles(files, spec)`, natural sort; Ctrl+F3 to F6 sort by name, extension, time, size (repeat reverses); Alt+. hidden files; Ctrl+F filter; `[panes]` `sort`, `reverse`, `dirs_first`, `natural`, `show_hidden` | tui | no |
| 4.3 | `dir-size` | `dirsize.go`; Space reports a directory's size | core | no |
| 4.4 | `rename` | Shift+F6 / Alt+R; prefilled, cursor before the extension; refuses `/`, `.`, `..` and existing names; `NOREPLACE`; undoable | core | yes |
| 4.5 | `multi-rename` | Ctrl+M; `[N]` `[E]` `[C]`, regex, case, live table; swaps through temp names; rollback on failure | tui | yes |
| 4.6 | `edit-open` | F4 / Alt+E through `tea.ExecProcess` with `$VISUAL`/`$EDITOR`; Shift+F4 creates with `O_EXCL`; `[[open]]` rules by MIME type; `xdg-open` started detached (`Setsid`) | tui | no |
| 4.7 | `history-hotlist` | Back and forward per pane (Alt+Left/Right, Alt+Y/U), Alt+H history, frecency in the state file, a recent section and Ctrl+\\ in the favorites | core | no |
| 4.8 | `tabs` | `tabs.go`; strip in the header from two tabs; Ctrl+T, Ctrl+W, Ctrl+Tab and Alt+PgDn/PgUp; restored from the state | tui | no |
| 4.9 | `quickview-info` | Ctrl+Q and Ctrl+L as display modes of the inactive pane, not modals; Tab focuses it to scroll | tui | no |
| 4.10 | `compare` | Shift+F2; 2 s mtime tolerance | core | no |
| 4.11 | `sync-dirs` | Full-panes modal view with an editable plan, run as a job; deleting orphans is opt-in and goes to the trash | core + tui | yes |
| 4.12 | `find-panelize` | Alt+F7 / Alt+/; `fd`/`rg` or a Go walk; `*searchSource` is local-backed; `planBatch` refuses duplicate destination names; Enter jumps to the file's directory | core | yes |
| 4.13 | `attrs-links` | chmod (recursive, files and directories split), chown, symlink (relative option), hardlink (same device); palette only | core | yes |
| 4.14 | `user-menu` | F2; `[[menu]]` with `%f %s %d %D`, single-quote escaped, run by `sh -c` in the pane's directory, pause after; a test that `$(touch pwned)` stays inert | tui | yes |
| 4.15 | `mouse` | Hit testing through the layout; click, double-click, wheel, header click sorts; `[view] mouse` | tui | no |

**Order.** Phase 1: 1.1, then 1.2, then 1.3; 1.4 runs in parallel. Phase 2: 2.1, then 2.2, then 2.3, 2.4 and 2.6; 2.7 alongside 2.2; 2.5 after 1.2. Phase 3: 3.1 and 3.2 together, then 3.3, then 3.4, 3.5 and 3.6, then 3.8 and 3.9; 3.7 last. Phase 4: 4.1, 4.3, 4.9; 4.2 before 4.8; 4.7 before 4.8; 4.4 before 4.5; 4.10 before 4.11; 4.6, 4.12, 4.13 and 4.14 are independent; 4.15 last.

**Conflicts.** `update.go` is frozen after 1.1. The shortcut table in DOCUMENTATION.md is never merged by hand: take main's and rerun `-update`. Conflicts in `actions.go`, `model.go` and `config.go` keep both sides. Work that touches `view.go` or the layout (2.6, 2.7, 3.4, 4.8, 4.15) is serialised. Run `go mod tidy` after a rebase. CLAUDE.md and this roadmap change only through `docs-keeper`.

**Tags.** `v0.2.0` after 1.1 to 1.4, `v0.3.0` after 2.7, `v0.4.0` after 3.9, `v0.5.0` after 4.15, each pushed once CI on `main` is green.

**Design choices that cut across branches.** Optional interfaces on a source: `spaceReporter` (free space) and `localBacked` (its paths are real OS paths, as in search results and the trash; such a source may feed copy, view, edit and trash, and is never a destination). A message type lives in its feature's file; `msg.go` keeps the shared ones. Quick view and the info panel are a display mode of the inactive pane. Tabs keep the inactive tabs' saved pane values per side, and `leftPane`/`rightPane` stay the current tab. Tests: plain-text goldens (`ansi.Strip` of `m.render()` on an in-memory source), a few `teatest` end-to-end flows, and one ANSI golden per theme. Hidden files stay shown until 4.2.

**Defaults adopted for the open user questions.** Tags are pushed after green CI. Trash does not ask (Ctrl+Z undoes it); permanent delete does. `+ - * Space` are commands while the search is empty. One-line F-key bar. Catppuccin is the default theme, LS_COLORS is off, icons are automatic, the mouse is on.

**Known defects to fix along the way** (all found by reading the code; each gets a regression test):

- Cursor index, not path, survives a reload, so it can land on another file. *(✅ 1.2)*
- No load sequence number: a slow stale listing can win. *(✅ 1.2)*
- `folderCreatedMsg` and `fileDeletedMsg` reload whichever pane is active when the result arrives. *(✅ 1.2)*
- `readDirectory` logs with `log.Printf` over the alternate screen. *(✅ 1.2)*
- Delete errors are joined with ", " into one log line; use `errors.Join`. *(✅ 1.2)*
- `..` gets `time.Now()` as its mtime, which makes goldens nondeterministic. *(✅ 1.2)*
- `getMountedDrives` unescapes only `\040` and `\011`, not every octal escape. *(✅ 1.2)*
- `x/exp/golden` registers a global `-update` flag, and `docs_test.go` defines it too ("flag redefined"). *(1.3)*
- Styles are package globals, which blocks themes and hot reload; the preview rewraps 100 KB on every key. *(✅ the heights are fixed by 1.1; ✅ 2.1 for the styles; ✅ 2.2 for the preview rewrap)*
- `launch` uses `Run()`, so `xdg-open` blocks. *(4.6)*
- `transferFiles` does not recheck clean files: one that appears between plan and execute is overwritten silently. *(✅ 3.1)*
- Quitting during a copy leaves `.twin-copy-*` files and partial cross-device move trees. *(✅ 3.1: quit cancels and waits up to 5 s; a hung device may still leave a temp file; ✅ 3.3: Quit asks before cancelling jobs)*
- `planBatch` accepts duplicate base names in one batch. *(4.12)*
- A clean destination that appears while the conflict dialog is open is overwritten, and so is an approved overwrite target that another program replaced before execution. Must fix in 3.1: `RENAME_NOREPLACE` for clean files, and a check of the destination's `fileID` against the one the plan saw for approved overwrites. *(✅ 3.1)*
- A broken or looping symlink was drawn like any file, `symlink.broken` was unused, and the `..` row showed no useful status line. *(✅ 2.2)*
- Long names wrapped or overflowed the pane row. *(✅ 2.2)*
- Terminal escape injection: control characters, ESC sequences, bidirectional controls and line separators in file names, paths, messages and previews were written to the terminal as they were. *(✅ fixed in 2.2: everything drawn goes through `safeText` / `safePreview`, and `TestHostileNamesRenderInert` covers the draw sites; the files keep their real names)*
- Quick-search text stays in the status bar after the matching file was moved away. *(4.1)*

## Libraries and tooling

Stay in the Charm ecosystem for UI and lean on small, well-known Go packages elsewhere; shell out to fast system tools (`git`, `fd`, `rg`, `udisksctl`) when present instead of reimplementing them.

| Need | Choice | Note |
| --- | --- | --- |
| TUI runtime, styling, widgets | Bubble Tea v2, Lip Gloss v2, Bubbles v2 | textinput, viewport, progress, help |
| Width and truncation | `charmbracelet/x/ansi`, `rivo/uniseg` | grapheme-correct widths for Hebrew/Russian/CJK/emoji |
| Git status | `git status --porcelain=v2 -z` via exec | much faster than go-git on large repos; cache per repo root |
| Config / paths | `BurntSushi/toml` (or `pelletier/go-toml/v2`), `adrg/xdg` | XDG-correct config and state dirs |
| File watching | `fsnotify/fsnotify` | debounce bursts before reloading |
| Trash | small in-repo implementation of the freedesktop spec | `.trashinfo` + `files/`, per-mount trash dirs |
| Syntax / Markdown preview | `alecthomas/chroma/v2`, `charm.land/glamour` | theme mapped to Twin tokens |
| MIME detection | `gabriel-vasile/mimetype` | for icons, openers, preview routing |
| Archives | `mholt/archives` | zip, tar.\*, 7z read; exposes `io/fs` |
| SFTP | `pkg/sftp` + `golang.org/x/crypto/ssh` | reads `~/.ssh/config` via `kevinburke/ssh_config` |
| Fuzzy matching | `sahilm/fuzzy` | ranked matches for palette and filters |
| UI tests | `charmbracelet/x/exp/teatest` | golden snapshots of rendered frames |
| Golden files | `charmbracelet/x/exp/golden` | plain-text goldens of `m.render()`; its `-update` flag is shared with `docs_test.go` |
| Atomic placement | `golang.org/x/sys/unix` | `Renameat2` with `RENAME_NOREPLACE` for clean files in a copy or move |
| Release / demos | goreleaser, `charmbracelet/vhs` | reproducible GIFs for README |

## Milestones and what to build next

Each phase ships as a tagged release, so Twin is usable (and dogfoodable) from v0.1 onward.

&#91;embedded content: release path · 9 phases, v0.1 to v1.0\]

Phases 0 to 4 run in order; preview, shell and virtual filesystems can be built in any order once the commander core lands, and all three feed 1.0.

**The first PRs:**

1. ✅ **Done** (branch `fix-data-safety`). Make `..` a pseudo-entry excluded from all operations; add `planBatch` that rejects src == dst and dest-inside-src; replace the conflict loop with a per-file queue and execute whole batches (clean + resolved) together. Add `fs_test.go` and model-level tests covering each case.
2. ✅ **Done** (branch `render-errors`). Render errors (toast + Alt+L log); keep the previous listing when a directory fails to load; resolve symlinked directories. Also: copy symlinks as links, and refuse to overwrite a file with itself through a hard link or symlink.
3. ✅ **Done** (branch `finish-phase0-high`). Close the remaining High bugs: moves fall back to copy + flush + delete across filesystems and merge into existing directories; copies keep mode and mtime, replace files atomically via a temp file (so an overwritten file becomes a new file: owned by the user, without its ACLs/xattrs, a symlink there is replaced instead of written through, other hard links keep the old content) and refuse FIFOs/devices; a directory is never copied or moved through a symlink at the destination; the favorites popup no longer leaks keys to the pane (a guard for now, the modal stack replaces it).
4. ✅ **Done** (branch `finish-phase0`). Close Phase 0: CI runs gofmt, go vet, golangci-lint (standard linters) and the tests on every push and on pull requests from forks; DOCUMENTATION.md is rewritten from `keys.go` and the code, with a test keeping its shortcut table in sync. Clearing the lint findings also made the clipboard fallback report a failed OSC 52 write instead of dropping it.
5. ✅ **Done** (branch `bubbletea-v2-modal-stack`). Bubble Tea, Lip Gloss and Bubbles v2, with the hand-rolled Kitty escape gone; a modal stack replaces the boolean chain, one file per dialog (generic confirm and text prompt, conflicts, favorites, log, preview); mkdir and quick search use `textinput`, so Hebrew, Russian and pasted text work and Backspace edits the search. Overwrite questions for a batch that was still being checked when another dialog opened wait under it, so keys typed into that dialog can't answer them; Alt/Ctrl shortcuts in a Hebrew or Russian layout use the key's US-layout letter, while ASCII layouts (AZERTY, Dvorak) keep the letter typed. Along the way: a preview result that arrives after its preview closed is ignored, the preview follows the pane when the terminal is resized, a modal can no longer push the other pane aside, and the status bar truncates by width instead of slicing bytes.
6. ✅ **Done** (branch `pane-source`). The pane is a component in `pane.go`, reading through a `Source` (`source.go`: `List`, `Parent`, `Open`) with the local filesystem as the only one so far. Sync Panes carries the source across; favorites return to the local filesystem; actions that change files or hand them to other programs are refused on any other source. The preview reads through the source and only its first 100 KB, cut at a whole character, and refuses FIFOs and devices instead of hanging on them. A pane that changes source drops its selection, and the commands that touch the disk take their sources and refuse non-local ones themselves.
7. ✅ **Done** (branch `actions-registry`). Every command is an action in `actions.go` with a name, title, help line, default keys, an `enabled` condition and a run function. The keymap, the hint bar and the shortcut table in DOCUMENTATION.md are generated from the actions, and `go test -run TestDocumentationShortcutTable -update` rewrites the table. Insert and Tab are actions too; F-keys are plain extra keys and Ctrl+C is a key of Quit. As before, the key of a disabled action does nothing and the key that opens the favorites or the log also closes it; the hint bar renders exactly as before.
8. ✅ **Done** (branch `config-state`). `$XDG_CONFIG_HOME/twin/config.toml` rebinds or unbinds any action in a `[keys]` section and is reread within two seconds of a change. A mistake (invalid TOML, an unknown setting, action, key or modifier, a key the pane or the quick search needs, a key given twice, Quit without a key) is reported and changes nothing. `$XDG_STATE_HOME/twin/state.json` keeps the favorites, saved as they change, and the right pane's directory, saved on quit or when the terminal closes; the right pane reopens there, or in the working directory if it is gone. Each save changes only what this session changed, and a state file Twin cannot read is never overwritten. The shortcut table gains each action's name for the config.
9. ✅ **Done** (branch `refactor-results`). Every result message implements `result` (`apply(m *model) tea.Cmd`) and lives next to the command that returns it; the preview's command and message moved into `modal_preview.go`, and `msg.go` holds only the interface. `msg_test.go` fails for a `XxxMsg` struct without `apply`. `Update` only routes: results, `tea.WindowSizeMsg` (to `m.resize`), keys (top modal, `runKey`, pane) and other input. A `layout` from `newLayout` sizes the panes and the bars below them, clamped at 0; the right pane takes the odd cell, `m.relayout` also keeps the cursors in view after a shrink, and the status bar and toast use `m.width`. `pane.listRows()` replaces the three `height-2` sums, so PgUp/PgDn move by the rows shown, and a long path is truncated at its start. `m.cfg` keeps the whole config, `loadConfig` returns it with the actions, and `configMsg.changed` tells a reread from an unchanged file. Behaviour is otherwise unchanged. Left open: the preview still rewraps its text on every key (2.2 in the plan), and long file names are not truncated.
10. ✅ **Done** (branch `release-workflow`, PR #50). Pushing a `v*` tag runs `.github/workflows/release.yml`, which calls `ci.yml` and then goreleaser (`.goreleaser.yaml`): Linux amd64 and arm64 archives with checksums, a GitHub release with notes from the merged PRs, and the version embedded as `main.version` (with a `debug.ReadBuildInfo` fallback) for `twin --version`. CLAUDE.md has a "Releasing" section. The release procedure checkbox in Phase 1 stays unticked until the first real tag has run the workflow.
11. ✅ **Done** (branch `git-status`, PR #52, data layer only). `git.go` reads `git status --porcelain=v2 -z --branch` safely for the panes. The policy for an untrusted repository was hardened over two `safety-auditor` rounds. Nothing is shown yet: the header, footer and file markers come with 2.6.
12. ✅ **Done** (branch `harden-panes`, plan item 1.2). Listings are numbered per pane and stale ones dropped; results carry their pane, source and directory, and `panesShowing` finds the panes to update; the cursor stays on its file across reloads and, after a delete, goes to the nearest surviving entry; a pane whose directory vanished goes up to the nearest ancestor with a message (`refreshCmd`); `Source.List` may return entries with an error, so unreadable entries are shown and reported instead of logged; `..` takes the parent's mtime through the optional `statSource`; `parseMounts` unescapes every octal sequence and `getMountedDrives` returns an error; the drives are read again when the favorites open; each delete failure is a log line of its own. Files are identified by `fileID` (device, inode, birth time, and change time where there is no birth time): a selection survives edits and chmod but drops a replaced file with a report, and delete, copy and move refuse a file that changed since it was listed. MkDir refuses `/`, `.` and `..`. Reviewed by `safety-auditor`, which found two destination-side gaps that stay open and are recorded in 3.1.
13. ✅ **Done** (branch `golden-tests`, plan item 1.3). Golden snapshots of the screen (startup, odd and tiny sizes, every dialog, long and non-Latin names and paths), cut to the terminal size, with an ANSI startup frame and teatest flows (enter and back, copy with a conflict answered n, quit). `docs_test.go` shares golden's `-update` flag. The hint bar now fits the terminal, and small terminals drop the bars before the panes.
14. ✅ **Done** (branch `theme`, plan item 2.1). `theme.go` holds a palette of semantic colours and the Catppuccin, Tokyo Night, Gruvbox and Nord themes in dark and light, plus `ansi` and `mono`; `newStyles` builds a `styles` struct from it and the model holds it as `m.styles`, so the package-level style variables are gone. The terminal's background (and colour profile) picks the mode and degrades 256 colours, 16 colours (ansi theme) and no colour (mono, also for `NO_COLOR`). `[theme]` `name`, `mode` and `[theme.colors]` are read from the config and reapplied live; a mistake changes nothing. The cursor row keeps an entry's colour only where it reads (3:1), and a selected entry under the cursor is bold and underlined. `TestGoldenThemes` has an ANSI golden per theme. The size and age colours came with 2.2 and the git colours with 2.6; `symlink.broken` waited for broken-link detection in 2.2.
15. ✅ **Done** (branch `palette-help-keybar`, plan item 2.7). The Alt hint bar is now a one-line F-key bar (`keyBarView`); the command palette (Ctrl+P, F9) and the help screen (F1) are modals generated from the actions, which gained `group` and `needs`. Copy Path is Alt+P only and shows a notice that is not logged. `sahilm/fuzzy` is the new dependency. The modifier layer of the plan is dropped (see 2.7 in Phase 2). Goldens for the bar, the palette and the help screen at several widths.
16. ✅ **Done** (branch `columns`, plan item 2.2). Pane drawing moved to `pane_view.go`. Full mode draws name, size, relative age and permissions; Brief mode draws names in up to three columns; Alt+T (`listing_mode`) switches the active pane, `[view] mode` and `columns` set the start, and `left` / `right` became pane keys that move a column in Brief mode (binding them is an error). Columns drop right to left as the pane narrows. `truncateMiddle` cuts long names and keeps an extension of up to 8 cells. A broken or looping link is marked by `file.BrokenLink` and drawn in `symlink.broken`; `..` shows its permissions in the status bar; the preview no longer rewraps on every key. Everything drawn from the filesystem goes through `safeText` / `safePreview`, which closes terminal escape injection through file names (`TestHostileNamesRenderInert`). `modal` gained the optional `resizer`; `writeClipboard` is stubbed in tests. Goldens at several widths in both modes. Left open: the git column (2.6), a heat colour scale for sizes, mc's other layouts.
17. ✅ **Done** (branch `icons-lscolors`, plan items 2.3 and 2.4). `icons.go` puts a Nerd Font icon in front of names, set by `[view] icons` (`auto`, `nerd`, `none`; auto follows kitty, WezTerm and Ghostty); `lscolors.go` reads `LS_COLORS` with GNU ls's precedence when `[theme] ls_colors` is on. The terminal's environment is read once into `m.env` in `initialModel`, so tests never depend on the terminal. `styles.entry` takes the LS style, and `lsOnCursor` keeps it on the cursor row only at 3:1 contrast. Row layout takes `rowFrame` and the icon's width into account. Goldens for the icon layouts and an ANSI golden for LS_COLORS. Left open: the LS_COLORS keys `ca`, `mh`, `do`, `rs`, `mi`, and detection beyond environment variables.
18. ✅ **Done** (branch `header-footer`, plan item 2.6). The path moved from the first content line into the top border, so `listRows` is the whole content height. `pane_header.go` draws the header and footer in the borders and decides what gives way as the pane narrows; `pane_git.go` wires `git.go` to the panes through `m.gitCmd`, the only place git is started, and draws the git column. `spaceReporter` is the optional source interface for free space (`localFS` uses `statfs`). `owner.go` looks owners up for the status line. `[view] git` turns git off live. Goldens at several widths, an ANSI golden for the header. Left open: the staged/unstaged totals in the footer, and `git.ignored`, which is defined but not drawn.
19. ✅ **Done** (branch `copy-engine`, plan item 3.1; three `safety-auditor` rounds and a final one). `copy.go` holds the engine: `transferFiles(ctx, items, destDir, move, prog)` with a `progress` interface (`start`, `current`, `addBytes`, `addFiles`, `wait`) for the job engine. Files are written in chunks to a `.twin-copy-*` file and renamed in whole; free destinations are created with `RENAME_NOREPLACE` (a placeholder fallback where the filesystem lacks it), approved overwrite targets are re-checked by identity, and a merge entry that is the same file as its source is refused. Free space is checked first. A failed or cancelled copy keeps what it completed and logs a line per file not copied (this replaces the plan's cleanup of the partial tree). A move on one filesystem is a rename; across filesystems each file is fsynced, the destination filesystems are flushed at the end, and a source is removed only when it and its copy are unchanged (`sourceState.matches`, size and time within 2 s on FAT/exFAT/FUSE, hard links in a moved tree handled). `jobSet` in `commands.go` lets `main` cancel running batches on quit, SIGHUP and SIGTERM and wait up to 5 s. Left open: no per-entry identity check inside an approved merge, a partial copy on FAT may stay after a failed item, a hung device may leave a temp file, no progress display or cancel key (3.3).
20. ✅ **Done** (branch `fsnotify`, plan item 3.2; `go-reviewer` and `safety-auditor`). `watch.go` watches the directories the panes show through one fsnotify watcher and reloads a pane through `refreshCmd` 200 ms after its changes settle, at most once a second in a burst, with the git status read at most every 5 s in a burst; pacing is per pane and `m.watchTick` is injectable. Events come through a channel-subscription command with a 50 ms collection window; failures are reported once; `[view] watch` switches it live. Ctrl+R (`reread`) reads the active pane and its git status again. The review found a navigation-undo bug and two cases where an operation could act on the wrong file; all fixed: when every selected file changed or is gone after a reload, copy, move and delete refuse (`selectionLost`) instead of using the cursor entry, a directory replaced under a pane is a new directory (cursor to the top, selection dropped, logged), and the delete prompt names folders and treats a symlink to a folder as a link. Left open: remote filesystems that report no changes, and `.twin-copy-*` files visible in listings during a copy.
21. ✅ **Done** (branch `job-engine`, plan item 3.3; two `safety-auditor` rounds). `jobs.go` holds the job manager: copy, move and delete are jobs that wait for a slot (`[jobs] concurrency`, live) and for earlier jobs whose paths overlap, found by `jobpaths.go` through symlinks, bind mounts, hard links and case-insensitive names. Pause is a gate in `progress.wait`, cancel a context; one coalesced subscription (at most 10 Hz, a 1 s heartbeat) feeds the status-bar line. Quit with jobs active asks first; SIGHUP and SIGTERM cancel and wait up to 5 s (`runTwin` in `main.go`). `delete.go` is a new fd-relative delete, and `mount.go` tells mount points apart (`STATX_MNT_ID`, else `st_dev`): no tree walk crosses one. The audits found that delete emptied a mounted drive inside the folder (older than this branch) and an alias race between jobs that touch one path under two names; both are fixed. Left open: no keys for pause or cancel until the job strip and panel (3.4); kernels before 5.8 cannot tell a bind mount of the same filesystem.
22. ✅ **Done** (branch `conflict-dialog`, plan item 3.5; `safety-auditor`). `modal_conflict.go` is the dialog in place of the source pane: both sides with size, age and date, choices overwrite or merge, skip, rename (automatic or typed, `taken` names from the plan, `checkFileName`) and overwrite-if-older (`ifOlder` and `srcMtime` in the engine's `target`, re-checked right before replacing), and an apply-to-all box on Tab. `keyGuard` in `modal.go` ignores keys until 0.5 s of quiet and spaces answers 0.2 s apart; `openBelow` and `uncoverer` arm a dialog that arrives from a command result. `checkTarget` also compares the change time, so an overwrite or merge is refused when anything in the destination changed. The auditor found, and the branch fixed, Caps Lock acting as overwrite-all, a held key answering every question, an in-place edit of the destination during overwrite-if-older, and steady typing answering the dialog as it appeared. Left open: no preview of the two files in the dialog.
23. ✅ **Done** (branch `trash-wiring`, second half of plan item 3.6; `safety-auditor`). F8, Alt+D and Delete trash the targets at once as a job (`trashJob`), asking only above 100 items; Delete stays with the quick search while it has text. Shift+F8 and Shift+Delete delete permanently and always ask. Items whose filesystem genuinely has no usable trash (the move would cross filesystems, no trash exists and none can be made at the top, the trash fails the safety checks) come back in `trashDoneMsg` and are offered in a "Delete for good?" panel (`modal_async_confirm.go`) that names the trash tried and why, and only Shift+Delete or Shift+F8 confirms, behind a `keyGuard`; kept items are selected again. Trash jobs into one trash run one after another and wait for jobs that touch it (`jobSpec.morePaths`). The config action `delete` is split into `trash` and `delete_permanently`; the old name is an error that names them. The auditor found, and the branch fixed, an asynchronous permanent-delete question that stray keys could answer, and ordinary errors (permissions, full disk, quota, I/O) offered as "no trash". Differs from the plan: the shared `.Trash/$uid` is used only where `.Trash` is root-owned and sticky; `m.lastTrash` keeps what was trashed for undo, which became `m.undo` in 3.9. Left open: Shift+F8 needs a terminal that reports it (the Linux console and rxvt send F20), Shift+Delete works everywhere; pause and cancel of a trash job wait for the jobs panel (3.4); the trash browser (3.8) and undo (3.9).
24. ✅ **Done** (branch `job-ui`, plan item 3.4). `view_jobs.go` draws the job strip between the panes and the status bar: a line per running, paused, queued or held job (glyph, kind, files, destination, bar, percent, throughput, time left), a flash of 4 s for a job that ended (8 s with `N errors — Alt+J` for a failed one), one summary line for more than 3 jobs or a short terminal, nothing when idle; the key bar drops before the strip and the strip before the status bar (`bars()` in `view.go`); ASCII glyphs on `TERM=linux` and `dumb`. `modal_jobs.go` is the panel on Alt+J: move, pause or resume (hold or release for a queued job), cancel (y/n for a running or paused job; a waiting job is cancelled at once by `cancelWaiting`, which decides under the manager's lock), the errors of a job, clear finished. `Update` now wraps `route` and calls `syncJobs()` after every message, so the strip, the panel and the layout use one snapshot. Replaces the status-bar progress line. Left open: the elapsed time includes paused time; no per-job priority or reordering.
25. ✅ **Done** (branch `undo`, plan item 3.9; `safety-auditor`: safe). `undo.go`: Ctrl+Z undoes the last move, trash or new folder after asking, from a stack of the last 50 (`undoStack` on `m.undo`, which replaces `m.lastTrash`); an entry is data and makes its inverse job. Copy, permanent delete and undo are not pushed, so there is no redo. `transferBatch` returns what went through (`batchResult`: `placedItem`s and the merged count), and a move pushes exactly those. Each item is re-checked right before it is undone: identity of what the operation left, the folder it came from (`openOrigin`, never through a link put there since), `RENAME_NOREPLACE`; a new folder goes only while it is the same folder and empty. Undo waits while a move, trash or undo job runs (`jobSpec.undoWait`), and a move back across devices is a full move job. Review fixes: a folder replaced by a link is refused, the prompt names the overwrite and merge caveats, entries are plain data. Differs from the plan: rename is not here, it pushes its own `undoMove` in 4.4. Left open: files a move overwrote cannot be brought back and merged folders are not undone.
