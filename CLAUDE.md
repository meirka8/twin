# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project

Twin Manager: a minimalistic two-pane TUI file manager written in Go, built with
[Bubble Tea v2](https://github.com/charmbracelet/bubbletea) (MVU framework),
[Lipgloss v2](https://github.com/charmbracelet/lipgloss) (styling) and `textinput` from
[Bubbles v2](https://github.com/charmbracelet/bubbles), imported as `charm.land/.../v2`.
The command is `twin-fm` (Debian ships an unrelated `twin`); the product is still Twin and the config and state folders stay `twin/`. The module is `github.com/meirka8/twin` and the licence MIT (`LICENSE`). Linux-focused (drive detection reads `/proc/mounts`, drives are listed with `lsblk` and mounted, unmounted and powered off with `udisksctl`, `umount` as the fallback; see `drives.go`).

## Commands

All of Twin's code is `package twin` in `internal/twin/`, split across many files, so always
build/run the package, not an individual file. `cmd/twin-fm/main.go` (`package main`) only calls `twin.Main()`. The
code is a package, not `package main`, because a second program (`twin-gui`, in the nested module `gui/`: see
"The GUI module" below) must share it and Go cannot import `package main`; `internal/twin` exports `Main` and, for
the GUI's host, the session of `session.go` (below).

```bash
go run ./cmd/twin-fm     # run the app
go build ./cmd/twin-fm   # build the ./twin-fm binary (named after the command's folder)
go vet ./...          # static checks
gofmt -l .            # check formatting (the one command here that also reads gui/)
golangci-lint run     # standard linters, configured in .golangci.yml
go test ./...         # run the tests
```

`./...` here is Twin's module only: `gui/` has a `go.mod` of its own, so `go build`, `go vet`, `go test` and
`golangci-lint run` at the root never see `twin-gui` or its tests. A change there, or one to what it builds on
(`session.go`, `internal/cellgrid`), is checked by the same commands run inside `gui/` ("The GUI module").

CI (`.github/workflows/ci.yml`) runs all of these on every push and must stay green: fix lint
findings rather than adding exclusions. It also sets `TWIN_XDEV_DIR` to a tmpfs so
`TestMoveAcrossRealDevices` runs a real cross-filesystem move, and fails if that test skips. It installs zsh, fish, ksh, mksh, tmux and 7-Zip (`p7zip-full`), and sets `TWIN_SHELLS_REQUIRED=1`
(`TestQuoteRoundTripRealShells` fails instead of skipping when sh, dash, bash, zsh, fish, ksh or mksh is
missing) and `TWIN_TMUX_REQUIRED=1` (the real tmux tests fail without tmux 3.0 or GNU `env -C`) and
`TWIN_7Z_REQUIRED=1` (`TestSevenZipRealProgram` fails without 7zz, 7z or 7za). A last
step fails the run unless `TestMoveAcrossRealDevices`, `TestTrashAcrossRealDevices`,
`TestTrashKeyAcrossRealDevices`, `TestQuoteRoundTripRealShells`, `TestRealTmuxSplit`,
`TestRealTmuxDetection`, `TestRealTmuxSplitFolderGone`, `TestSevenZipRealProgram`, `TestUserInputCounts`
(skips without Bubble Tea's source, as under `-trimpath`) and `TestTerminalPluginInTwin` (skips without `/dev/ptmx`) passed in the log.
The tmpfs has `nr_inodes` for `perf_test.go`'s folder of 100,000 entries: a separate step, without
`-race`, runs `TWIN_PERF_REQUIRED=1 go test -run 'TestFirstPaint100k$|TestPerfRenderFlat$' ./internal/twin` (the
first paint, best of 5, under 250 ms or `TWIN_PERF_LIMIT_MS`; skipped under `-race`), and the last
step also fails the run unless both passed in that step's log.
The counting gates of `perf_test.go` (`TestPerf*`: styles and icons only for the rows shown, one sort a
listing, one statx an entry, one owner lookup a uid, a 100k render under 3× a 1k one) run in every
`go test`; they count through `perfHooks` (`perf_hooks.go`), nil outside them. `TWIN_PERF=1` adds their
100k on-disk cases. `TWIN_XDEV_DIR=/dev/shm go test -run '^$' -bench FirstPaint100k -benchtime 10x ./internal/twin`
gives the time of each stage (the goal: 100 ms on a desktop, warm).

The `gui` job checks the nested module, run inside `gui/` with the Go version of `gui/go.mod`: `gofmt`,
`go mod tidy -diff` and `go mod verify` (a change of the root `go.mod` usually needs `go mod tidy` in
`gui/` too), `go vet` and golangci-lint (the root's `.golangci.yml`) both without and with `-tags prod`,
a `CGO_ENABLED=0 -tags prod` build of `twin-gui` for linux/amd64 and linux/arm64, and `go test -race`
with and without the tag, with `fonts-dejavu-core` installed and no display or GPU. Twin's packages
are tested twice: the `test` job runs them on the versions the root `go.mod` pins, which `twin-fm`
ships with, and the last step of `gui` (`go test github.com/meirka8/twin/internal/...`) on the newer
ones the GUI module resolves, which `twin-gui` is built with. That second run is a plain `go test`,
without `-race`, the tmpfs or the `*_REQUIRED` variables.

`fs_test.go` covers the filesystem helpers with `t.TempDir()`; `fs_list_test.go` the parallel listing (the same entries as the serial one, a swapped folder, the parallel natural sort, `hasTargets`, the key bar's height). `update_test.go` drives
`Update` with key messages and runs the returned commands (see its `send` helper; `sendDropping` does the same but skips the messages a callback names), which is
how to test anything that goes through the modal flow. A model from `newModel` has no config
or state path, so tests never touch the real ones; tests of `initialModel` point `HOME` and
`XDG_*` at temporary directories (see `startIn` in `state_test.go`). Tests stub `lookupUser` (owner names) and `diskFree` (free space) so a header or status line
is the same on every machine. `TestMain` (`trash_ui_test.go`) points `XDG_DATA_HOME` at a temporary directory for the whole test binary, so no test trashes into the real home trash: keep it that way. It also sets `newMuxProbe` to `noMuxProbe`
(`multiplexer_test.go`), so no model finds the tmux or zellij the tests may run in, let alone splits it: a test
of splits gives its model a probe of its own. `docs_test.go` checks that the
shortcut table in DOCUMENTATION.md is the one generated from `actions.go`;
`go test ./internal/twin -run TestDocumentationShortcutTable -update` rewrites it. `docs_site_test.go` does the same for the documentation site, `docs/` (GitHub Pages, built by
`.github/workflows/pages.yml` with `actions/jekyll-build-pages`, theme `jekyll-theme-minimal`): `index.md`
(the README), `keys.md` (a table per help group, through `shortcutTable`), `configuration.md` and
`plugins.md` and `window.md` (sections of DOCUMENTATION.md, other links retargeted at the manual) and `manual.md`
(DOCUMENTATION.md whole) are generated and never edited: `go test ./internal/twin -run TestDocsSite -update` rewrites
them, and the test fails when they are stale. `man_test.go` generates the man page `twin-fm.1` the same way (`go test ./internal/twin -run TestManPage -update`), its flags checked
against `newFlagSet` in `main.go`. Tests run in `internal/twin/`, so a file at the repo root (DOCUMENTATION.md, `docs/`, `twin-fm.1`, `docs/demo`) is reached through `atRoot(name)` of `repo_root_test.go` (`repoRoot` is `../..`), never by a bare relative path. `fuzz_test.go` holds the parsers' fuzz targets; a plain `go test` runs
only their seeds, and most check only for panics.

No test calls `t.Parallel`: the preview registry is global, and tests that swap it or `previewCacheLimit` would race.

`golden_test.go` compares rendered screens with golden files in `testdata/` (plain text,
`ansi.Strip` of `m.render()` cut to the terminal by `frame`, plus one with colours,
`TestGoldenStartupANSI`), and
`e2e_test.go` runs short flows in a real program through `teatest` (`probe` records the
model's state so a flow can wait for each step) and compares the last frame. The panes are
on `fixtureFS` (`memSource` of `sources_test.go` with modes and times), an in-memory source with fixed paths, modes and times (its `heads` map gives folder branches), or, for what works
on the local filesystem only, under `longTempDir`, whose path is too long for a pane header
to show more than its fixed tail; the tests run in UTC. So a frame never depends on the
machine. `go test ./... -update` (or `./internal/twin`) rewrites the golden files (and the shortcut table: both
use the `-update` flag of `x/exp/golden`, which `docs_test.go` looks up rather than defines);
regenerate them only for a change you meant, and read the diff of `testdata/` before
committing it.

## Architecture

The app follows Bubble Tea's Model-View-Update (MVU) pattern, split across files by
responsibility rather than by feature. The files below are all in `internal/twin/` (their names are given bare);
only `cmd/twin-fm/main.go` is elsewhere:

- `model.go` — the `model` struct (whole app state: both panes, the modal stack `modals`, the
  error log, favorites, `previews` (the `*previewRunner` of `preview.go`) and `viewSeq` (numbers the viewer's requests), the terminal size `width`/`height`, the config as last read `cfg`, the
  config and state paths, and `onScreen`, what a `Session`'s window shows for drags, see
  `drag_screen.go`). `initialModel()` builds the starting state
  from the working directory, the state and the config; `newModel()` is the same without them,
  for tests. `Init()` kicks off the initial directory loads for both panes, reports what went
  wrong reading the config and state (`startErrorMsg`) and starts watching the config file. `activePane()` / `inactivePane()` return pointers
  to the panes; `panes()` both, `panesShowing(src, dir, dirID)` those on a directory under any path. `file.Shown` is the name a
  pane draws in place of `Name` (a search result's path; `shownName()` gives either) and
  `file.dotted()` says whether it is hidden (a hidden folder on the way counts).
- `pane.go` — the `pane` component: one directory of a `Source` (`source`, `path`), its
  listing, cursor, viewport, selection and quick-search `textinput`. `loadDirectoryCmd` /
  `reloadCmd` / `refreshCmd` list a directory through `listDir(src, dir, spec)`, which sorts it by the pane's `sortSpec` and
  puts `..` from `Source.Parent` in front (`listReal` is the same for a `realDirSource` (SFTP):
  REALPATH, then `listDirAs(src, real, dir, spec)` lists the real folder under the pane's path,
  then a second REALPATH; `directoryLoadedMsg.realDir` / `pane.realDir` record it when both
  agree, else the listing notes it changed; a connection's failure on the first REALPATH is
  the result at once, with `keepShown`; the climb uses it too); `refreshCmd` is for after an operation and
  climbs to the nearest existing ancestor. Each request takes the next `loadSeq` through `pane.ask(src, dir)`, the only place that sets
  `pending`, `pendingSrc` and `pendingDir` (`TestOnlyAskSetsPending`), by which `pane.leaving()` says the pane is on
  its way to another folder; the result
  carries its pane id, `seq`, source and directory, and `applyListing` installs it only if it is
  the last request or a newer listing of the directory shown (`shownSeq`). `pane.all` is the whole listing, `pane.files` what the pane shows of it: `arrange()` rebuilds
  `files` from `all` after a sort, a filter, a hidden-files toggle or a listing, and the cursor,
  the viewport and the counts follow `files`. `targets()` /
  `selectedFiles()` pick what an operation acts on, and skip selected entries the pane hides
  (`leftOutNote` tells the user which were left out; with none shown, the action refuses); `toggleSelection()` is Insert;
  `update()` handles navigation and quick search; `listingMode` (Full or Brief) is the pane's
  own, toggled by Alt+T. `file.BrokenLink` marks a link that is broken or loops. A listing also
  carries what the header and status line show, read in the command (`listCmd`): `file.Owner`,
  `file.LinkTarget` and the free space (`free`, `freeKnown`, through `spaceReporter`); `itemCount`
  is the entries without `..`. `heads` (by path), `headsSeq`, `headsFor`, `headsBusy` and
  `headsAgain` are the folder branches of `folder_branches.go`; a new directory clears `heads`. The git fields are `git` (the `*gitStatus` of the repository, nil
  outside one), `gitMarks` (by name), `gitRoot` and `gitSeq`. The model has `gitCache`, `gitErrs`
  (roots whose failure is logged already) and `home` (what a header writes as `~`; empty in tests).
- `pane_header.go` — the pane's top and bottom border: `pane.header` (breadcrumb, git branch,
  free space) and `pane.footer` (selection with its size, item count) return a `borderText`
  that `borderLine` fits to the width, dropping parts in a fixed order (see the comment at the
  top). Pure drawing: no I/O. The path is here, not in the content, so `listRows` is the whole
  content height. A `span` carries what a click on it does in named fields, `part` (a
  `headerPart`) and `tab`; `borderText.placement(width)` is where `borderLine` puts the title
  and the note, and `spanAt(width, x)` finds the span under a cell by it. `span.drawn` is the
  span's text with the marks of its right-to-left text, for a window (`bidi.go`): only
  `renderSpans` reads it, so the widths and `headerHit`, which slices `span.text` by cells, go by
  the unmarked text. `span.as(drawn)` sets it, and only when it takes the cells of the text
  (the same `ansi.StringWidth`): the second guard of a rule that should never need it (`marked`
  in `bidi.go`). `pathSpan` and `crumbMarks` make the path's; `crumbMarks` works out which bytes
  are an archive's name or a host's label from the pane (the name whole, or what a cut left of
  it), never from the text, where a folder's own name may hold `:`.
- `pane_git.go` — `m.gitCmd(p, refresh)` is the only place git is wired to a pane: it asks
  `gitCache` for the status inside a command and `gitLoadedMsg` installs it (marks, branch);
  nothing else calls git. `m.setGit` starts or stops it when `[view] git` changes. A failure is
  logged once per root.
- `folder_head.go` — folder branches' reader (the header comment has the rules).
  `folderHeadSource` is an optional `Source` interface (`FolderHeads(ctx, dir, dirID, folders)`
  → `map[path]folderHead`); `localFS.FolderHeads` reads the file `HEAD` of each listed subfolder
  that is a repository's top: no git process, no git config, never an error. Each folder is
  looked at by `headStatx` (`AT_SYMLINK_NOFOLLOW|AT_NO_AUTOMOUNT|AT_STATX_DONT_SYNC`) and left
  alone unless a directory on the listed folder's mount and not a mount root, opened `O_PATH`
  through `headOpenDir`; a `gitdir:` file is resolved by hand (`headWalk.resolve`, one
  component at a time, symlink hops bounded), each mount entered must be allowed
  (`readMountKinds` from `mount.go`, `headFSNames`; types in `headFSTypes`); `readSmallAt`
  opens `HEAD` `O_PATH|O_NOFOLLOW` and rereads it through `/proc/self/fd`. `folderHeadLimit`
  (300) and `folderHeadBudget` (250 ms) are variables tests change.
- `folder_branches.go` — `[view] folder_branches` (`viewConfig.folderBranchesOn`). `headsCmd`
  reads a pane's heads in a command after a listing (`listedHeadsCmd` from `directoryLoadedMsg`),
  one in flight per pane (`headsBusy`, `headsAgain`); `headsFor` / `headsKey` make a watch burst
  skip a read when the folders are the same. `folderHeadsMsg` is dropped unless pane, source,
  directory, `dirID` (`sameDir`) and seq still match. `setFolderBranches` follows a config
  change. `branchLabel` fits the glyph or ` [ref]` and the ref to the free cells (`minBranchRef`
  = 2) and draws through `safeText`.
- `owner.go` — `ownerName(uid)` looks the user up once per uid (`lookupUser`, which tests stub);
  `ownerOf(info)` for a `fs.FileInfo`; `groupName(gid)` through `lookupGroup`, which tests stub too. Run in a command, never in `View`.
- `panel.go` — quick view (Ctrl+Q) and info (Ctrl+L): `m.panel`, a `sidePanel`, a display mode of
  the inactive pane, not a modal. `syncPanel` runs after every message in `Update`, compares what
  the active cursor is on (`panelKey`) with `want`, and only schedules a numbered read after
  `panelDelay` (80 ms; 0 in tests) as a `panelDueMsg`; `panelReadMsg` (info only) is dropped unless its `seq`
  and `want` are still current. Quick view is the preview pipeline's `slotPanel` (`preview.go`):
  `quickRequest` makes the request, a cache hit shows at once (`showQuick`; the command still
  checks the file is the one cached) and a miss waits `panelDelay`; moving on cancels the read
  under way, and `previewDoneMsg.applyPanel` installs the document. `folderSummary` lists a folder. `togglePanel` switches the mode, `switchPane`
  (Tab) moves the keyboard to the panel (`focused`), where `panelKeyPress` scrolls and Esc gives it
  back and any other key runs its action. The hidden pane is untouched and stays live, so Copy and
  Move still go to its directory. While the panel has the keyboard the status line is its key hint (`m.panelHint`, from the viewer keys that apply to `m.panelViewer()`; `sidePanel.kind` is the kind shown).
- `preview.go` — the preview pipeline under F3 and quick view (the header comment has the rules).
  Previewers register in `init`: `registerPreviewer(kind, p)`, `registerExts`, `registerMIMEs`
  (a duplicate panics; the header says which later step owns which extension, MIME type and
  kind). `detectKind(f, head)` goes: folder, broken link, empty, registered extension,
  registered MIME type of the head, else text or binary. A `previewer` has `traits()`
  (`previewTraits`: `bySize` caches per text area size, `noCache`, `wholeFile` reads through
  `req.open`, `localOnly`) and `preview(req)`, which returns a `previewStage`: a `previewDoc` and
  an optional `next` func for a richer stage, run as another command. `previewDoc` has `lines`,
  `note`, `partial`, `pager` (a `previewPager`, fetched a range at a time, the viewer only) and
  `image`, which bypasses `sgrOnly`. A stage with `transient` set is a fallback for now (out of
  time, no program) and is never cached. `finish` cuts a document at `previewDocMax` (4 MiB)
  with `capDoc`, whatever the previewer. `previewOptions` carry the user's toggles (`hex`,
  `diff`, `raw`, `noWrap`, `noSyntax`, `noMarkdown`, `noPrograms`, `noImage`); `cacheKey`
  zeroes `noWrap` and `noImage` for a document that is not sized (width and height 0), so they
  do not split its cache entry. `req.open()` opens through the source and records on
  Close whether the file was still the one listed (`readCheck`). The `previewRunner`
  (`m.previews`, shared between model copies like `gitCache`) has two slots, `slotViewer` and
  `slotPanel`, one request each: `start`, `fetch`, `cancel`, `lookup`. Its cache is an LRU of
  `previewCacheLimit` (32 MiB), keyed by the listing (path, `fileID`, mtime, size; the source,
  or `localFS` for a `localBacked` one), `styleGen`, options and, for `bySize`, the area. A
  document is stored only if `readMatchesListing` held for every read (a symlink's target is
  never cached; a source that is not local needs `exactSource`) and a hit is checked with
  `stillListed` in the command. Results are `previewDoneMsg` (with `kept` when a previewer
  failed and text/binary stands in) and `previewPageMsg`; both name slot and `seq`, and a stale
  one is dropped. `viewerLines` and `quickLines` word a document for each consumer.
  `previewDoc.reads` and `names` say how a window reads the lines and where their names are
  (`bidi_doc.go`): no text, so a document stays the same bytes in both programs. A rich
  previewer (chroma, glamour) gives the file's text to `stripControls` first and its output
  to `sgrOnly`; the runner passes every line through `sgrLines` (`sgrOnly` plus a reset when an
  SGR is left open). Which file does what: `preview_text.go`, `preview_markdown.go`,
  `preview_hex.go`, `preview_dir.go`, `preview_diff.go`, `preview_image.go`,
  `preview_tools.go`, `preview_archive.go`, below.
- `preview_text.go` — highlighting (`syntaxKind`; the header comment has the rules): chroma with
  `styles.syntax` (a `syntaxClass` per token, `syntaxClassOf`), two stages (plain text, then
  highlighted as `next`), JSON laid out by `json.Indent` (`jsonLimit`, `maxIndentDepth`).
  `highlightLimit`, `highlightLineLimit` and `highlightBudget` decide when a file stays plain,
  with a notice line (`withNotice`: "Not highlighted: ..."); `runBudgeted` runs the work under
  `richBudget(slot)` with one run at a time per slot (chroma's regexp2 can backtrack for long).
  The text goes through `stripControls` first.
- `preview_markdown.go` — Markdown (`markdownKind`; `bySize`, `wholeFile`): glamour renders in a
  child process, `renderInChild`, which is Twin's own executable run with `markdownChildEnv`
  set; `Main` and `TestMain` (`trash_ui_test.go`) call `markdownChild` first when it is, and
  nothing else of Twin starts. The child has memory and CPU limits, its own process group and
  a `markdownOutLimit`; the parent kills it at `richBudget`. `markdownTooComplex` keeps nested
  or huge documents from it, and `safeReferences` turns numeric references to stripped
  characters into U+FFFD. Where it is not rendered the source is shown highlighted under
  "Not rendered: ...". `styles.markdown` has the colours; no colour renders with glamour's ASCII
  layout.
- `preview_hex.go` — the hex view (`hexKind`) and the previewer of `binaryKind`; any file when
  `previewOptions.hex`. `newHexLayout` picks 16, 8, 4, 2 or 1 bytes a row for the width. A local
  file longer than `hexHeadBytes` also gets a `hexPager`, which holds no open file: each fetch
  reopens through the source and checks the file is still the one found.
- `preview_dir.go` — the folder preview (`folderKind`, `noCache`): a tree two levels deep
  through `Source.List` (`dirTreeMax`, `dirTreeMinPerFolder`, never through a symlink), and for a
  local folder a second stage that walks sizes with the `sizeWalk` of `dirsize.go`
  (`dirSizeBudget`, `dirSizeEntries`; "≥" when cut). `previewRequest.counted` is what the pane
  counted already.
- `preview_diff.go` — the git diff (`diffKind`, never detected: `previewOptions.diff`, `noCache`).
  `diffSpecFor(pane, file)` makes the `gitDiffSpec` from the pane's git status (or says why not);
  `diffStyles` colours it from the theme's git tokens; `togglePanelDiff` is `d` in quick view.
  Local filesystem only.
- `preview_image.go` — pictures (`imageKind`, `bySize`): decoded in-process and drawn in half
  blocks (`previewImage.halfBlocks`; `imageLines` is what the consumers draw). Refused before
  decoding by `imageMaxBytes`, `imageMaxPixels` and `imageMaxDecoded` (`bytesPerPixel`); a
  decoder's panic is caught by `guarded`; `imageBudget` bounds it. Transparency is drawn over
  `styles.imageBg` (half blocks), which `m.termBg` (the terminal's reported background; `theme.go`) sets.
- `preview_kitty.go` — pictures through the Kitty graphics protocol (the header comment has the
  rules): the picture is sent once as a virtual placement and drawn as a grid of U+10EEEE
  placeholders, with the row and column as diacritics and the image id as the foreground colour,
  so Bubble Tea's renderer moves and clears them like text. `m.graphics()` gives the
  `graphicsSpec` (kitty, indexed, tmux, cell size), which is part of `previewOptions` and so of
  the cache key. Ids come from `newKittyID`; on 256 colours the low byte is the colour (16 to
  255) and the high byte a third diacritic. The document holds a `*kittyImage` made in the
  command, with the send escape already built (Update only copies bytes). `imageLines(lines,
  img, g, w, h)` returns the lines and `placed`, the `*kittyImage` it put placeholders for;
  `pictureLines` is the consumers' call. Sending is state in `m.kitty` (`kittyState`):
  `syncImages`, after every message, queues the deletion of what is no longer placed and the
  sending of what is new; `kittyWrite` sends the queue as one `tea.RawMsg` at a time and
  waits for it to reach Update, relying on Bubble Tea passing a RawMsg to Update right after
  writing it. `resendImages` and `stale` redo everything after a program ran in the terminal
  (`programExitedMsg`); `refitPictures` asks again when the area or graphics change;
  `cellSizeCmd` reads the cell size (`cellSizeMsg`, TIOCGWINSZ). `graphicsGoodbye` in `Main`
  deletes what is sent when Twin ends. `terminalEnv.kitty` and `.tmux` (`model.go`) say what the
  terminal is. An id already placed with another picture draws half blocks. A Session's host may
  ask for other pictures than a terminal gets: `graphicsSpec.maxPixels` (0 is `kittyMaxPixels`,
  2^21), `maxSide` (0 is any) and `uncompressed` (`png.NoCompression` in place of `BestSpeed`),
  from `terminalEnv.picturePixels`, `pictureSide` and `pictureUncompressed`, which only
  `sessionEnv` sets; `sendSize(w, h, dw, dh, maxPixels, maxSide)` applies the first two. They are
  part of `graphicsSpec`, so of the preview cache's key; `twin-fm` has them zero, and
  `TestKittyPictureLimits` holds its picture to the bytes it always wrote.
- `preview_kitty_decode.go` — the protocol read back, for a host that draws the pictures itself
  (the GUI's window; the header comment has the rules): `DecodeGraphics(b)` turns the bytes of
  one call of `SessionOptions.Graphics` into `GraphicsCommand`s (`ID`, `Delete`, or `Cols`, `Rows`
  and `PNG`), all of them or an error. It is no parser of the protocol: each command it finds is
  written again by `kittyTransmit` or `kittyDelete` and refused unless that gives the very bytes
  read, so it cannot drift from what Twin writes (`TestDecodeGraphics`, `FuzzDecodeGraphics`: what
  it accepts is what Twin writes for it). `twin-fm` never calls it.
- `preview_tools.go` — PDF (`pdfKind`, pdftotext and pdfinfo) and media (`mediaKind`, ffprobe),
  `localOnly`. `lookTool` finds the program; `req.open` gives `toolFile`, handed over as fd 3,
  never a path; `runPreviewTool` runs an argv with no shell, an empty environment, `toolLimits`
  by `limitProcess` and its own process group, under `previewToolTimeout` and
  `toolOutputLimit`. A note for a missing program is a `transient` stage. Read the header before
  changing an argv: a test pins them.
- `preview_archive.go` — archive listings (`archiveKind`, `bySize`), read in-process and never
  unpacked to disk: a zip by its central directory, a tar as a stream (`namedTar`), single
  compressed files, at most `archiveMaxEntries`; `archiveColumnsFor` fits the columns;
  `guardArchive` turns a decoder's panic into a note. A 7z is listed by 7-Zip
  (`sevenZipStages`, `list7zPreview`: local files only, within `archiveTimeBudget`, a transient
  note without the program or with `[preview] programs` off). Its reading code is
  shared with the archive source, in `archive_read.go`.
- `archive_7z.go` — 7z archives through the installed 7-Zip program (the header comment has the
  rules): `sevenZipTool` (7zz, 7z, 7za; tests replace it, and `TestMain` makes it missing through
  `lookTool`) runs `sevenZipListArgs` (`l -slt`) and `sevenZipReadArgs` (`x -so`, `-spd -ssc -r-`,
  the member as one argument after `--` and `/proc/self/fd/3`), both pinned by a test, through
  `start7z`: the archive as fd 3, an environment of `LC_ALL`, `TZ=UTC0` and `PATH`
  (`sevenZipEnvExtra` is for the fake), its own process group, `sevenZipLimits` (`RLIMIT_FSIZE`
  0). `parse7zListing` reads the technical listing as it comes (`sevenZipItem`, `sevenZipHead`:
  solid, error lines); `build7zIndex` feeds it to the same `archiveIndex` (`memberAt.sz`, a
  `sevenZipMember`: the name as listed, CRC, encrypted, `why` it cannot be asked for:
  `errSevenZipInexact`, `errSevenZipTwice`; a folder with data is left out, `errSevenZipDirData`)
  and reads up to `sevenZipLinkReads` link targets (`sevenZipSolidLinkReads` in a solid archive).
  `open7zMember` returns a `checkedMember` over `sevenZipOutput` (size and CRC checked, the
  program's failure is the read's error, Close kills it). `errSevenZipLocked` is an archive with
  encrypted names. The fake program is the test binary (`fake7z`, `archive_7z_test.go`,
  `TWIN_FAKE_7Z` in `TestMain`); it logs its argv by datagram, since `RLIMIT_FSIZE` 0 keeps it
  from writing a file.
- `archive_read.go` — what the preview and the archive source share: `archiveEntry` (with
  `zipMember`, where a zip member's data is: local header offset, sizes, method, flags, CRC),
  `sniffArchive` / `isTarHeader` / `namedTar` (formats by magic, then extension),
  `zipDirectory` (also the `base` of a zip with a stub in front) and `walkZip` (the central
  directory record by record, zip64 sizes and offset), `decompressor` (gzip, bzip2, xz, zstd
  with `xzDictMax`, `zstdWindowMax`), `overBound`, `guardArchive`. No filesystem access.
- `archive_index.go` — the in-memory tree of an archive (the header comment has the rules):
  `buildArchiveIndex(ctx, ra, size, name, prog)` → `*archiveIndex` of `archiveNode`s (name,
  parent, `children` for a folder, mode, size, mtime, link, `memberAt`: a zip's `zipMember`, a
  tar member's data offset in the unpacked stream, `sparse`). `split` cleans a stored name
  (`..` and NUL leave the entry out, a leading `/` is read from the top, `\` separates in a
  zip), `add` puts it in (last wins, a folder beats a file, implied folders made), `charge`
  holds `archiveIndexMax` (1,000,000) and `archiveIndexMemMax`; `notes` / `note` give the
  `listNote` of what was left out. A tar is read by `tar.Reader` over `streamPos` / `seekPos`
  (a plain tar seeks over data); hard links copy their target's data (`hardMissing` else);
  types come from the typeflag (`tarPerm`), a zip's mode keeps one type (`oneType`), a zip
  symlink's target is its data (`archiveLinkMax`). `progressAt` reports the bytes and calls
  `prog.wait` at every read (pause, cancel). `openZipMember` (store, deflate, bzip2, zstd, xz;
  encrypted and unknown methods refused) and `openTarMember` (a plain tar by offset; a
  compressed one unpacked from the start through `skipReader`, which looks at ctx every
  `skipChunk`) return a `checkedMember`, which refuses data longer or shorter than listed and
  a bad CRC (`errMemberLonger`, `errMemberShorter`, `errMemberDamaged`).
- `archive_source.go` — `*archiveSource` (the header comment has the rules): `outer`,
  `outerDir`, `path`, `name`, `file` (`archiveFile`: a local path with the `fileID` read, change
  time included, or `spill`, the unnamed copy of a member), `idx`, `depth`, its job key. An
  `importSource`, `nestedSource` (`Leave` at `/` gives outer, outerDir, the archive's path),
  `jobKeyer` (the archive's key joined with the member; `outerKey`) and `contextOpener`.
  `List` at `/` returns the index's `listNote`; `Parent("/")` is `""`; `OpenContext` reopens
  the file (`archiveFile.open`, `errArchiveChanged` unless it is still the one read), builds
  the decoder under `guardSource` and reads through `memberReader` (`guardedReader`), so a
  decoder's panic is an error; `decompressor` is a variable for that test. A folder that is a
  file now lists as `ENOTDIR` and `fs.ErrNotExist`, so the pane climbs.
  Entering: `openFileMsg` (now with the pane, its folder and the file) calls `enterOrOpenCmd`
  unless `[archives] enter = false` or an `[[open]]` rule with no `mime` matches by name
  (`openedByName`); `browsable` decides from the head of a local file (`namedArchive`, a
  compressed name with `tarInside`, or no archive name and an exact `archiveMIMEs` type; a
  `.jar` opens) and by the name alone for a member of another source, and returns
  `archiveEnterMsg`, which starts `archiveIndexJob` (a `jobIndex`, "read", keyed by the
  archive's path). `readArchive` checks `unchanged`, opens the local file
  (`openLocalArchive`) or, inside another source, spills it with `spillMember` into
  `unnamedFile` (O_TMPFILE in `$XDG_RUNTIME_DIR` or the temp dir, `archiveSpillMax` 1 GiB,
  `archiveMaxDepth` 4); `archiveIndexedMsg.apply` loads the pane only if it is still where Enter
  was pressed. Ctrl+R on an archive pane is `rereadArchiveCmd` → `archiveCheckedMsg`: the
  same file reloads, a changed one is indexed again and the pane stays in its folder (climbing).
  The header shows `name.zip:/path` (`pane.breadcrumb`).
- `capped_exec.go` — `cappedBuffer` (output kept to a limit, `Over`) and `limitProcess` /
  `procLimit` (resource limits set on a child from outside), shared by git, find, the Markdown
  child and the preview programs.
- `panel_info.go` — what info shows: `readInfo` (in a command: `statx`, owner and group, link
  target, MIME) and `infoFields`, which also draws from the model (folder size, git mark).
  `mountFor` finds the mount by mount ID through `mountByID`, which reads `mountInfoFile`
  (`/proc/self/mountinfo`; tests set it to `os.DevNull`), else by the longest mount point. Non-local
  sources get only what the listing has.
- `panel_view.go` — `m.panelView(w, h)`: a box the size of the inactive pane, the mode and name in
  the top border, `→ dir` of the hidden pane in the bottom one; `panelLines` wraps the text or
  the fields. Pure drawing.
- `pane_view.go` — the pane's rendering (`briefCellWidth`, the width of a Brief column, is shared with `pane.entryAt` in `mouse.go`): `pane.view(st, listing)` with the model's `m.listing()`
  (mode, columns, `m.now` for relative ages, which tests fix), `fullRow` / `briefRow` and `fitRow`
  to fit a row to the width, names cut by `truncateMiddle`. Columns drop right to left. `nameCell`
  puts the icon in front of a name; `listing.fitColumns` leaves room for it, so columns drop
  before the icon does; `rowFrame` is the 2 cells of space around a name. `nameCell` and `fitName`
  take the `bidiMarks` of the styles (`st.bidi`): in a window a name with right-to-left letters is
  marked as one text after it is cut, the icon, a link's `@` and a wrong record's `!` outside the
  marks, a search result's path folder by folder (`bidi.go`).
- `bidi.go` — right-to-left text in a `Session`'s window (the header comment has the rules).
  `bidiMarks` (a bool: `bidiOff`, the zero value and twin-fm's, and `bidiOn`) wraps a piece of
  text in ECMA-48's SDS (ESC [ 2 ] before a text read from the right, ESC [ 1 ] from the left,
  ESC [ 0 ] after it): `text(s)` at the direction of its first letter, `path(s)` each folder by
  itself with the slashes outside, both `s` itself with the marks off or with no right-to-left
  character; and `field(s)`, which marks whatever `s` holds, from the left when it has no
  right-to-left character at all, for a text that stands right beside what a click tells apart
  from it: the titles of the key bar (`keyBarView`), whose keys have nothing between them.
  `m.bidi()` is on only in a session (`onScreen.on`) with `[gui] bidi` (`guiConfig.bidiOn`, nil is
  true); `restyle` and `startSessionWith` put it in `styles.bidi`, and `m.look()` in `Look.Bidi`.
  So twin-fm's frames are byte for byte what they were (`TestBidiLeavesTwinFM`), and a window's
  frame without its marks is twin-fm's. Marks go on last, after truncation, never before
  wrapping (a wrapped mark is left open over the line's end; `TestBidiMarksSurvive` holds what
  `ansi` and lipgloss do with one). `marked(start, s)` is the one place a text gets its marks,
  and a mark never stands inside a grapheme cluster: what `s` starts with that joins the
  character before it (a combining or spacing mark, a joiner, a variation selector, an emoji
  modifier) stays before the start, and what it ends with that joins the one after it (a
  prepended mark) after the end (`joinedEnds`, `joinsLetter`, which ask the clustering
  `ansi.StringWidth` counts by, with a letter for the neighbour; no table). So a marked text
  takes the very cells it takes unmarked, and the layout, which is worked out without the
  marks, holds: `TestBidiMarksAtClusterEdges` tries every character that reaches a frame.
  Two marked texts never stand side by side with nothing between them. `direction(s)` finds a text's right-to-left characters and
  whether one comes before any left-to-right letter: `rtlStrong` is the classes R and AL of
  UAX #9 by blocks (`rtlBlock`), without the combining marks (`unicode.M`) and the characters of
  `rtlWeak` (26 ranges: Arabic-Indic digits, their separators, ornaments: numbers and neutrals to
  the rules, so a name of those alone is not marked and is drawn as stored); `ltrLetter` is a
  letter outside those blocks. Twin's own programs import no table of classes;
  `TestBidiDirectionIsTheGrids` holds the property the marks need, for every code point:
  whatever the grid would turn round, `direction` finds. `name(s)` is the one place that says how
  a name is read (from the side of its first letter): every name goes through it, a folder of a
  path too (`path`), and `entry(f, s)` is what a pane shows for `f` (a search result's is a path).
  `crumb(s, label, tail)` marks a breadcrumb: its folders, the `…` of one cut at its start
  outside and at its left, `label` bytes a name of their own (an archive's, a host's), `tail`
  bytes left as they are (what a search looked for), the spaces at its end outside.
  `whole(s)` is what keeps a field from running over a box's border: a Lip Gloss box wraps a
  row it measures wider than itself, and to it (as to `ansi.Truncate` and `ansi.Wrap`) an
  ASCII character with a spacing mark on it, a blank most of all, is two cells where
  `ansi.StringWidth` and the grid have one, so the start of a marked text can stay on one row
  and its end go to the next. `whole` takes the marks out of every row that has them not
  whole (`marksWhole`: a start, then its end, in turn, none open at the row's end);
  `panesView` runs it on each box (a pane, the panel, a dialog's pane view) and `render` on
  the frame, so no site has to foretell what its box will do (`TestBidiWholeRows`,
  `TestBidiBoxWrapsARow`, and `wholeMarks` in every sweep of frames).
  `lines(lines)` mends what wrapping does to a marked text: every line gets its marks whole,
  and the pieces of a wrapped text the direction of the whole; at a line's ends the marks keep
  to the clusters as `marked` does (a line stands between an indent and padding), and no field
  of nothing is made. Marked: the entry names
  (`fitName`), a folder's branch after its name (`branchLabel`), a column's text (the trash's
  origin, in `fullRow`), the key bar's titles; and the lines around the panes: the header's
  path (`pane.pathSpan`, `crumbMarks`), its git branch and its tab labels (the number outside;
  a search's tab, `tabStrip.searches`, only up to what was looked for),
  the status line's name, owner, link target and trash origin (`entryStatus`), the panel's
  borders (`panelHeader`, `panelFooter`), info's values that are a file's text
  (`infoField.kind`, `marked`: before the value is wrapped, then `lines`; the id after an
  owner's or a group's name is a `tail`, outside), the viewer's title,
  and the folders of a job's line (`stripLabel`, each of a sync's two by itself). A border's
  span keeps its text unmarked for the widths, the fitting and the clicks (`span.text`); the
  marked form is `span.drawn`, which only `renderSpans` reads. Twin's own English is never
  marked. The documents of the viewer and quick view are marked line by line where they are
  drawn (`bidi_doc.go`), and so is the value of every text field (`bidi_input.go`). A dialog
  marks what it draws as a value of its own, at its draw site, after the cut: a name through
  `name`, a path through `path`, a host as ssh writes it through `target` (user, host and port
  each by itself, `@` and `:` outside), a plugin's or the menu's text through `text`, a help
  text's wrapped lines through `paragraph` (each line from the side of the whole's first
  letter, the padding outside) and an action's keys through `keys` (Twin's list, read from the
  left whatever letter is bound). `inside(s, before, after, uncut, mark)` marks the value in a
  line of Twin's that was cut as a whole (`Owner of NAME`, `New name for NAME:`, `on NAME`, a
  job's entry after its counts), so the cut stays twin-fm's; a line that wraps around its
  values (the Connect dialog's) is marked before it wraps and mended with `lines`. Two values
  on a row are two texts with Twin's separator outside both (the multi-rename table's arrow,
  the columns of the drive picker). Left to the grid's rule for unmarked text, on purpose: a
  sentence built in the model or in an error that holds a name (notices, errors, the log, a
  question, a prompt's label, a job's title and its errors in the jobs panel); never mark
  inside one, and never make a whole sentence a text. Tests: `bidi_dialog_test.go`
  (`dialogScenes`, used by `TestBidiLeavesTwinFM` and `TestBidiFieldsAreOneHit`;
  `TestBidiDialogFields` pins each row's fields, `TestBidiDialogNarrow` the narrow layouts,
  `TestBidiDialogMarks` the four helpers). A new place that
  marks text must keep a marked text within one thing a click tells apart, and two such things
  that stand side by side with no box-drawing character, `/`, `|` or two blanks between them
  must each be a `field` (`TestBidiFieldsAreOneHit` sweeps the widths from 4 to 200 for that, every eighth of them under the race detector);
  a file's text can make no mark (`safeText`, `sgrOnly`; `TestBidiMarksCannotBeForged`,
  `TestHostileNamesRenderInert`).
- `bidi_input.go` — right-to-left text in Twin's text fields, in a window (the header comment
  has the rules). Every field is a `textinput` drawn by its `View`, with a virtual cursor: a
  cell of the value in another style, or a blank in that style after its last character.
  Twin hands the host no cursor of its own (the host's `placeIME` is the status line's
  start), so the cursor is drawn where its cell goes. `bidiMarks.input(in, place)` is
  `in.View()` with the value in view and the cursor's cell as one field, read from the side
  of the whole value's first letter (`direction(in.Value())`, not of the part in view), the
  prompt outside; every site that drew `in.View()` calls it (`inputModal`, `cmdlineModal`,
  `filterLine`, the find, connect, pack, multi-rename, owner and conflict dialogs, the
  palette). `fieldPlace` says how it is laid out, and `fieldPlace.flushRight` is the one
  place that chooses where a right-to-left value sits: `fieldLine` (a prompt of the status
  line, a pane's filter) the value's cells after the prompt, `fieldBox` (a dialog's field)
  the input's whole width, so the value is flush right; `inputFill` splits the blanks `View`
  fills a field's width with from the value. `fieldShell` is shell text, read from the left
  whatever it holds: the command line, and through `bidiMarks.shell` each line of the command
  history; the command line's prompt marks its folder as a path, and `matchNames` each match
  of a completion (`matchLine.render`). The quick search's chip and a filter that is set are
  `text`. Nothing in `Update` changed: Left and Right move in the stored order. No mark is
  ever in a value (marks are made at draw time), and a value holds no ESC: `textinput`
  drops control characters. Only the command line, the filter and the pack dialog's name
  scroll a value wider than the field; the other fields get their width when they are drawn
  only, so a wider value is cut or wrapped by the dialog's box, in twin-fm too. Tests:
  `bidi_input_test.go` (`fieldScenes`, `fieldValues`, `shownScenes`, used by
  `TestBidiLeavesTwinFM`, `TestBidiFieldsAreOneHit` and `TestHostileNamesRenderInert` too;
  `TestBidiFieldsRead`, `TestBidiValuesShown`, `TestBidiInput`,
  `TestBidiFieldsKeepTheirValue`).
- `bidi_doc.go` — right-to-left text in the documents of the viewer and quick view, in a
  window (the header comment has the rules). No mark is ever in a `previewDoc`: the cache is
  not keyed by `[gui] bidi` and twin-fm draws the same document. The consumers mark the lines
  they show when they draw them (`previewModal.marked` in `paneView`, `sidePanel.marked` in
  `panelView`), each through `docLayout.line`. A document says how it reads in
  `previewDoc.reads` (a `docReading`: `readText` paragraphs, `readCode`, `readDiff`,
  `readDiffText`, `readMarkdown`, `readNames`, `readNothing`; `reading()` falls back on the
  kind; the syntax previewer sets `readCode` at every stage, the Markdown one `readText` for
  its source and `readMarkdown` once rendered, the diff previewer `readDiffText` unless the
  file's extension is a syntax one) and where its names are in `previewDoc.names` (`docName`:
  line, bytes from and to, `path`; from `treeName` / `treeAt`, the size rows, `archiveEntry.row`
  and `innerFile.doc`; `capDoc` and `finish`, through `keptNames`, drop those of a line cut or
  changed by `sgrLines`). `docLayout` (`previewModal.layout`, `sidePanel.layout`; made by
  `layoutOf(doc, extra)`) holds both with `bases`, a `lineBase` per line shown, which `laidOut`
  makes inside `wrapped(width, marks)`, for a window only (`laid`): twin-fm's wrapping is the
  code it was. `textBases` gives every line a paragraph was wrapped into the paragraph's base
  (`fromRight`: its first letter, by `lineDirection`, which skips SGR), by counting each
  paragraph's lines off the one wrapping there is (`wrapCounts`: a paragraph's lines are those
  that hold its bytes that are neither blanks nor of a style's sequences, `inked`; nothing is
  wrapped a second time, but one paragraph where lines with no such byte could be its own or
  the next one's; if the counts do not come out even, each line is read by itself;
  `TestBidiWrapCounts`); `basePiece` is a line after its
  paragraph's first. `markdownBases` reads Twin's own Markdown layout (`markdownStyle`) block
  by block (`markdownBlock`: a paragraph, an item with the lines it was wrapped into, a quote,
  a code block, a table: `baseCells` with the table's width, its rule `baseAsIs`). `line`
  makes the field: `baseRTL` the line `filled` with the blanks up to the area's width, so it
  is flush right (only where those blanks come to the width); `baseLTR` a field only if the
  line holds a right-to-left character; `cellFields` a table's cells; a diff's first column
  and the blanks past the area's width outside; a line whose text is wider than its area (a
  document made for another width) is not marked. Names go through `namesIn`, only while the
  line still starts with the document's bytes up to the name's end (`of` maps the lines of a
  listing that was wrapped). Tests: `bidi_doc_test.go` (`docScenes`, used by
  `TestBidiLeavesTwinFM` and `TestBidiFieldsAreOneHit` too; `TestBidiDocFields`,
  `TestBidiDocsRead`, `TestBidiParagraphs`, `TestBidiDocLine`, `TestBidiMarkdownBases`,
  `TestBidiDocNames`, `TestBidiDiffReading`) and the documents' places in
  `TestBidiMarksAtClusterEdges`. A new previewer whose kind `reading()` does not know sets
  `reads`, and one that writes names says where they are.
- `icons.go` — Nerd Font icons: `iconOf(file)` looks up kind (`..`, broken link, link, directory
  and `dirIcons`), then whole name (`nameIcons`), the name before its first dot (`stemIcons`),
  the extension (`extIcons`), then the execute bit, then a plain file. `iconModes` are the values
  of `[view] icons`; `iconWidth` is the 2 cells of glyph and space. `nerdFontTerminal(getenv)`
  decides `auto` from the environment; `m.showIcons()` applies the setting.
- `lscolors.go` — `parseLSColors` reads `LS_COLORS` into `lsColors` (type styles, `*suffix`
  entries, `ln=target`); `parseSGR` turns SGR parameters into a style and a bad entry is skipped
  silently. `resolveSuffixes` gives GNU ls's precedence: newest entry first, and case counts
  only between entries that differ by case alone with different styles. `lsColors.style(file)`
  picks the style as ls does (link, directory bits, setuid/setgid/execute, suffix, `fi`) and
  says whether LS_COLORS has one. `lsFallThrough` lists the types that, empty or `0`, fall
  through to the next rule.
- `eza_theme.go` — `[theme] eza` (`themeConfig.Eza`: true, false or a path; `checkEza`), eza's
  `theme.yml` (the header comment has the rules). `loadConfig` calls `themeConfig.loadEza(getenv)`,
  which finds the file (`ezaCandidates`: `$EZA_CONFIG_DIR`, else the XDG config folder's `eza/`,
  `theme.yml` then `theme.yaml`), reads it with `readEzaFile` (regular only, `O_NONBLOCK`,
  `ezaThemeMax` 64 KiB, which bounds the parser's memory) and parses it with `parseEzaTheme` (go.yaml.in/yaml/v3 into a `yaml.Node`,
  `countNodes` under `ezaNodeMax`, then read by hand: `deref` follows an alias a few hops, never
  expands a tree), giving an `ezaTheme`: `tokens` by token name (`ezaTokens` is the mapping),
  `names` (`ezaNames`: whole names and lower-case extensions, foreground, bold and italic only)
  and `ignored` (eza's keys Twin leaves out; unknown keys are not listed). The result is
  `themeConfig.eza` (`ezaLoad`: theme, path, `ezaStamp`, `err`, `none`); a theme file's mistake is
  `ezaLoad.err`, reported by `initialModel` and `configMsg.apply`, never a refusal of the config.
  `m.ezaStamp` is watched with the config (`watchConfigCmd(path, stamp, eza)`), and
  `m.ezaNotices` (from `setConfig`) logs the ignored keys or the missing file. Precedence, as eza's:
  a token is `[theme.colors]`, else theme.yml, else the theme (`pick`); with `ls_colors`, LS_COLORS
  comes over that in `styles.entry`, its types over the kinds and its suffixes, su and sg over
  `styles.eza` (`lsColors.beforeNames`), but not its fi; `themeConfig.ownColors` drops it with `[theme.colors]`. `FuzzEzaTheme`
  fuzzes the parser.
- `source.go` — the `Source` interface (`List`, `Parent`, `Open`) and `localFS`; the other
  implementations are the trash, search results, archives and SFTP. A pane reads only through
  its source. `List` may return entries together with an error (some could
  not be read): the pane shows them and reports it; no entries means the directory was not read.
  An error wrapped in `listNote` is one the listing stands with, even with no entries.
  Optional interfaces: `statSource` (the time of `..`), `dirIdentifier` (`DirID`, to
  recognise a directory under another path), `folderHeadSource` (`FolderHeads`, the branches
  of folder_branches.go), `realDirSource` (`RealDir`, the folder a path leads to: SFTP; the
  pane records it as `pane.realDir`, set by `listReal` in the listing), `contextOpener` (`OpenContext`; `openIn(ctx, src, path)` uses it,
  as the import engine, the previews and the spill do) and `spaceReporter` (`FreeSpace`, for the header;
  `localFS` uses `diskFree`, which tests stub). Everything that changes files or hands them to another program
  (copy, move, delete, mkdir, xdg-open, favorites) runs only on `localFS`, so a path of another
  source never reaches `os`: the shortcut refuses with `localOnly` for the user's sake, and the
  command, which takes the source(s), checks again. Copy Path is the exception: it copies text.
  An SFTP pane's own writes (copy in, mkdir, rename, delete) go to the server over SFTP, never
  through `os` (upload.go, sftp_write.go; `remoteWritable`).
  A pane that changes source drops its selection, since paths of different sources can look
  alike. Sources are compared with `==`; add `var _ = assertComparable[T]` for a new one.
  A plan carries the destination pane's `dirID` (`transferPlannedMsg.destID`, through the
  conflict dialog to `transferJobTo`), so a batch goes only into the folder listed
  (`checkDestFolder`, `transferBatchInto`, `importBatch`; `errDestReplaced`).
  `transferRouteFor(move, src, dst)` decides copy and move (`transferSources` is its error):
  into `localFS` from `localFS` or, copy only, from a `localBacked` source (its paths are real
  OS paths: the trash, search results) is `routeCopy` (copy.go); a copy from an
  `importSource` (marker interface: an archive or a remote filesystem whose files are read
  through `List`/`Open`, the listing giving mode, size, time and `LinkTarget`) is `routeImport`
  (import.go), and a move from one `errCopyOnly`; a copy from `localFS` into an `uploadDest`
  (`*sftpSource`) is `routeUpload` (upload.go), a move into one `errUploadCopyOnly`; anything else as `localOnly` words it.
  `readsLocal(src)` is local or `localBacked`. `localOnly` refuses a `trashSource` with
  `errTrashReadOnly`, a `*searchSource` with `errSearchReadOnly`, an `*sftpSource` with
  "works on the local filesystem only, not on HOST" and an `importSource` with
  `errImportReadOnly`; `localFiles(action, src)` is `localOnly` that also
  lets search results through, for an action on single files where each is (edit);
  `remoteWritable(action, src)` is `localOnly` that also lets an `*sftpSource` through, for
  MkDir, Rename (one entry; Multi-Rename stays `localOnly`) and Delete (sftp_write.go). A
  `jobKeyer` (`JobKey(path) (key, local)`) names a source's paths for the job queue (see
  jobpaths.go). A `nestedSource` is left at its top: `Leave(dir)` returns the outer source,
  its directory and the entry to focus there (an archive inside an archive goes up one
  level), or an empty directory for `pane.back`, the local directory the pane entered the
  outermost one from (trash, search results); `pane.leaveCmd` loads it.
- `trash_source.go` — `trashSource`, an empty struct: the merged listing of every trash
  (`listTrashRoot`, one `trashEntry` per item in `file.Trash`) at `trashRoot`, and the real
  `files/` directories below a trashed folder. It is a `localBacked` and a `nestedSource`: Esc,
  Backspace and `..` at the top call `pane.leaveCmd`, which returns to `pane.back`, the local
  directory the pane entered from. `trashMountTops` reads `/proc/mounts` through `readMounts`
  and lists local filesystems only (an allowlist of types, so network and FUSE mounts are
  never touched); `uniqueNames` refuses a batch with two equal names, which the trash can have.
- `trash_browser.go` — what the trash pane does with its items, only on whole items at the top
  (`trashItems`): `restoreTargets` (Alt+Z) runs `trashRestoreJob`, which calls `restoreItems`
  (shared with the undo of a trash, one `untrash` per item) and offers the other pane's folder
  for items whose folder is gone; `deleteFromTrash` (Shift+F8) and `emptyTrash` run
  `trashDeleteJob` through `removeTrashEntries`, which removes a file in `files/` only while it
  is the one listed and its `.trashinfo` only while its `infoID` is the listed record's.
  `emptyTrash` counts first as a `jobCount` job (`planEmptyTrash`, cancellable) and then asks in
  an `asyncConfirm`, removing only what it counted. `forgetTrashed` drops the entries of items
  gone from the trash from the undo stack.
- `update.go` — `Update()` wraps `route`, which does the routing below, and calls `m.syncJobs()`,
  `m.syncPanel()` and `m.syncScreen()` after every message (see `view_jobs.go`, `panel.go`, `drag_screen.go`). A `result` (see `msg.go`) applies itself, whatever modal
  is open; `tea.WindowSizeMsg` goes to `m.resize`; a key (`updateKey`) goes to the modal on
  top of the stack if there is one, otherwise (when the panel has the keyboard) to `panelKeyPress`, otherwise to the action bound to it (`runKey`) and then to
  the active pane's `update()`; any other message (pastes) goes to the top modal or the pane
  (`updateInput`); a `tea.MouseMsg` goes to `updateMouse` (`mouse.go`). `reportError` and the toast (`toastExpiredMsg`) live here; `m.notify` (in `model.go`) shows an
  info notice in the status bar, not logged, which an error toast hides.
- `modal.go` — the `modal` interface and the stack (`openModal`, `setModal`,
  `updateTopModal`). Modals are values: `update(m *model, msg)` returns the modal's new state,
  or nil to close it, and may open another modal over itself with `m.openModal`. A modal
  renders either `statusView` (a line in the status bar) or `paneView` (a box in place of the
  active pane). The panes show the topmost modal with a pane view, so a confirm over the
  favorites leaves the list visible; the status bar shows only the top modal's line. A modal
  that arrives from a command result rather than a key (the conflict modal, on
  `transferPlannedMsg`'s `apply`) is opened with `m.openBelow`, which puts it at the bottom of
  the stack, so keys typed into a dialog that was opened in the meantime never answer it. A
  modal that implements `uncoverer` is told (`uncovered`) when it comes on top by itself:
  from `openBelow` onto an empty stack, or because the modal over it closed. `keyGuard`
  (embedded as a value) keeps such a dialog from taking a stray or held key: `arm` starts a
  quiet spell (`surfaceDelay`, 0.5 s with no key at all before one counts), `answered` makes
  the next key need `keyGap` (0.2 s) since the previous press, and `blocks` is asked first in
  `update`. A dialog that refuses a key's request must `arm` again, so keys typed on do not
  answer what it shows next. Times come from `m.keyClock` (`time.Now`; tests set it). A `wideModal` (`wide()`) is drawn over both panes, with the width of both
  boxes (`panesView` in `view.go`). A modal that keeps something sized for the pane
  implements the optional `resizer`, which `relayout` calls. One file per dialog: `modal_confirm.go` and `modal_input.go` (generic y/n
  question and text prompt, each taking a callback; `confirmModal` embeds `keyGuard`, whose zero value blocks nothing, so only one opened with `openBelow` or after an ignored key waits), `modal_async_confirm.go` (`asyncConfirm`, the question a result asks, here "Delete for good?": it embeds `keyGuard`, is opened with `openBelow`, and only Shift+Delete or Shift+F8 confirms; Esc, Enter and n dismiss it, every other key is ignored), `modal_conflict.go` (the conflict dialog:
  source and destination side by side; Overwrite/Merge, Skip, Rename, Overwrite if older, and an
  "apply to all" box on Tab; it runs the copy/move batch. A decided item is a `transferItem`
  with the new destination name when renamed and the `ifOlder` flag; `batchPlan.taken` holds
  the destination's names at plan time, so an automatic name avoids them and the batch;
  `checkFileName` validates a typed name), `modal_favorites.go` (`favoritesModal` also lists the Recent directories, a snapshot ranked when it opens so the order holds while it is open; `d` there calls `m.forget`), `modal_history.go` (the Alt+H list; Enter moves through `dirHistory.moveTo`, leaving the history as it is), `modal_log.go`,
  `modal_jobs.go` (the jobs panel: `jobsModal`; `cancelJob` asks the manager's `cancelWaiting`, which decides under the lock whether a job has a place yet, so a waiting job is cancelled at once and a running one after a y/n),
  `modal_palette.go` (the command palette: fuzzy match over title, name and help with
  `sahilm/fuzzy`; Enter on a disabled action shows its `needs`), `modal_help.go` (the help
  screen, generated from `paneKeys` with `paneKeyHelp` and from the actions by `group`),
  `modal_preview.go` (the viewer, `slotViewer` of `preview.go`: F3 always reads, a cached
  document only fills it first; `content` is the document's lines as `viewerLines` made them;
  a paged document is fetched `pageLines` (512) lines at a time through its pager and not wrapped;
  `viewerKeys` is the one table of its keys, h (and F4), d, r and w, each with an `applies`, and
  `viewerHint` draws the hint line from it through the `hinter` interface of `view.go`, as
  `modal_help.go` lists it; the model's `previewModal.reset` empties what the content made
  (`fixedWidth` for a document made for a width, `picture`, `kind`, `filled` when the cache
  filled it), and `refitViewers` asks again when the width changes). The panel handles the same
  keys in `panelKeyPress`, except F4; `panelKey` carries them (`hex`, `diff`, `raw`, `noWrap`)
  so a change reads again.
- `edit.go` — F4 and Shift+F4. `editorCommand` gives `$VISUAL`, else `$EDITOR`, else `vi`,
  split by `splitCommand` (quotes and backslash, never a shell). `runInTerminal` runs a program
  in Twin's terminal through `execProcess` (`tea.ExecProcess`; tests stub it and the default
  panics, so a test that forgets to stub it fails) and ends in `programExitedMsg`, which
  rereads both panes. Paths go to the program absolute and without `--` (`checkAbsolute`).
  `new_file` creates the file with `O_EXCL`, so nothing is replaced. `editFileCmd(paneID, src, f)`
  takes the listed file and refuses one that is no longer it (`unchanged`; for a search result
  `searchSource.checkResult`).
  `runWith(..., runOptions{env, shown, tooBig, note, dirFile, passDir})` is `runInTerminal` with
  options for the user menu, Ctrl+O and the command line (an environment, nil being Twin's; the E2BIG
  hint; `recheck`, the look at the files again that a session takes once its terminal is open
  (`hostedHooks`; twin-fm never calls it); `note`, shown by `programExitedMsg` when Twin returns; `dirFile`, the folder opened by
  `openRunDir`, which the program starts in through `/proc/self/fd/N`; `passDir`, which also gives
  it as fd 3); `programExitedMsg.shown` says the exit status was shown in the terminal already, so a failing
  status is only logged, with no toast. `execProcess` runs a `flushingExec` (`terminal_exec.go`).
- `terminal_emulator.go` — the `[gui]` section (`guiConfig`, checked by both programs: `terminal`,
  and the font settings of `window_look.go`; it holds a slice, so it is never compared, and
  `terminalHost.setConfig` keeps only the terminal) and
  `terminalCommand`, pure: the emulator and its arguments from `[gui] terminal`, `$TERMINAL`,
  `systemTerminals`, `knownTerminals` (the table says which arguments were verified). Tests never find
  a real one: `TestMain` replaces `terminalLook` and unsets `$TERMINAL`. `[gui] bidi` (`Bidi
  *bool`, `bidiOn()` in `bidi.go`: nil is true) is a field of the same section.
- `terminal_host.go` — a session's side of a program in a terminal emulator (the header comment has
  the rules and the protocol). `terminalHost.run(cmd, hostedHooks)` stands for `cmd.Run`: it opens
  the folder, listens on a one-shot SOCK_SEQPACKET socket in a folder of the
  session's own, `$XDG_RUNTIME_DIR/twin/gui/RANDOM/` (`lockedSocketDir`, on the `socketDir` it shares with ssh's
  control directory; held by an `flock`, by which `sweepSockets` tells a killed Twin's from a live
  one's, never by process id), starts `EMULATOR ... SELF --in-terminal SOCKET TOKEN`
  (`startTerminal`), waits `terminalConnectWait` for the trampoline (`accept`, `greet`: SO_PEERCRED,
  token, version), calls `hosted.recheck`, sends the request and the descriptors (SCM_RIGHTS), calls
  `hosted.sent` and waits for how it ended (`readTerminalResult`: `*hostedExitError`, which
  `isExitStatus` takes as an exit status, `*hostedStartError`, `errTerminalGone`). An emulator's exit
  with success means nothing (hand-over to a server) and it is never killed. `halt` / `cleanUp` are
  Close's: the programs run on, but for a terminal plugin (`hostedHooks.plugin`,
  `terminalRequest.Plugin`), which its trampoline ends; `hostedHooks.kill` sends `packetKill` for one
  that wrote too much, and waits `killWait` for the answer. The flags of `packetExited` say that the
  terminal was closed or a plugin stopped too often; `terminalVersion` goes up with any change of the
  protocol. At most `terminalsMax` at a time. What keeps a program from being
  handed over (`handOver`) is a `*notStartedError`: worded without the program's name, with no reread,
  and a refused command line is the draft again. Residual risk: any process running as the user
  can read the token from the command line, connect first and receive the request (argv,
  environment, the folder's descriptor), can report a status for a program that never ran and, for a
  terminal plugin, write its reply; a
  sandbox that shares the runtime folder and sees host PIDs can do the same and reach a folder
  outside it through the descriptor. The barriers are the 0700 folders and the same-uid check on
  both ends, that is, the user's own account. A replacement between the recheck and the exec is still
  possible, as in twin-fm.
  **Twin is in use while the terminal opens and while the program runs** (up to `terminalConnectWait`
  and for hours), so a caller of `programInTerminal` repeats in `recheck` every check it made at the key
  press, folders passed by path included, and its result never acts on the pane as it is by then:
  `programExitedMsg` only rereads (after a listing on its way: `whenListed`, `paneRereadMsg`), and
  a plugin's moves wait for such a listing too (`pluginMovesMsg`) and then pass `plugin_reply.go`'s guards;
  `sshLoginMsg` / `sftpConnectedMsg` move the pane only if it still shows what it did (`paneSpot`).
- `terminal_child.go` — the trampoline, `terminalChild`: this program run by the emulator (the
  header comment has the rules). It marks every descriptor close-on-exec, asks the session what to
  run, refuses without a terminal (`errNoTTY`) and runs it as the terminal's foreground group (`lendTerminal`, `waitExitStops`,
  `setForeground`, shared with `plugin_terminal.go`), never killing it, except a terminal plugin
  (own group always, `Pdeathsig`, RLIMIT_CORE 0 set on the trampoline before the start; the group killed when
  the leader ends, on `packetKill`, past `pluginStopsMax` stops, and `terminalPluginGrace` (2 s) after the
  SIGHUP it gets when its terminal closes or `watchSession` sees the session gone; `terminalHungUp` looks
  at the terminal once more when it ends); `terminalEnviron` is the
  caller's environment with the variables of `terminalVar` from the trampoline's own. Tests
  (`terminal_host_test.go`, `terminal_session_test.go`): the test binary is the emulator
  (`fakeTerminal`), the trampoline and the program (`fakeHosted`), told apart by their first
  argument; `hostedLab` is where they report.
- `terminal_exec.go` — `flushingExec`, the `tea.ExecCommand` of `execProcess`: after the program
  exits it discards the terminal's unread input (`flushInput`, TCFLSH), so keys typed while a program
  ran never reach Twin's panes.
- `shell.go` — Ctrl+O (`shell`; the header comment has the rules) and the `[shell]` section,
  `shellConfig`: `program` (else `$SHELL`, else `/bin/sh`; `checkShellProgram` wants one program),
  `history_size`, `pause` (`pauses()`), `split` (`splitAuto()`). `runShell` / `shellSplit` call
  `shellWith(m.splitPlan(...))`; `shellCmd` runs in a command: `openRunDir` (folder opened, checked
  against `dirID`), then a split or `runWith` with `shellEnv` (menuEnv without `OLDPWD`, `PWD` the
  folder, `TWIN_SHELL_LEVEL` + 1). `m.shellLevel` is `TWIN_SHELL_LEVEL` at start (`shellLevelOf`);
  `shellNestedMsg` says once that Twin runs inside a Twin shell. On the trash or search results the
  shell starts in `pane.backDir()`.
- `shell_quote.go` — quoting for the user's shell, pure (the header comment has the rules).
  `quoterFor(program)` gives a `shellQuoter` of a family (`shellFamily`: POSIX, bash-like for bash and zsh,
  fish, unknown); `quote` / `quoteWords(words, asName)` always quote (zsh global aliases) and write
  what must not appear as itself as `$'\xNN'` or fish `\XNN`, or refuse it (`errShellEscapes` for POSIX,
  `errShellUnknown`). Every output survives `textinput`'s sanitizing unchanged, so never set the
  field's `CharLimit`. `bareWord(k, s, asName)` and `bareAt(line, end)` let path completion write a
  word bare (never zsh or an unknown shell; ASCII `_ . / - + @ :` only, not digits alone; for bash
  and POSIX shells only with a `/`; only before a blank, `;`, `&` (not for fish), `|` or `)`, or at
  the end of the line). `insertionAt` says where a word may go and whether a space goes either side;
  `wordAt`, `unquote` and `commonPrefix` serve completion.
- `cmdline_history.go` — `cmdHistory`, the command line's history file (`history` beside
  `state.json`, 0600, its own `history.lock`; the header comment has the rules): `record` in Update
  (memory only), `load` and `save` in commands (`cmdHistorySavedMsg`, `cmdHistoryLoadedMsg`), both
  under `lockFile` (`state.go`) with a bounded wait; `seed` for lines that are never saved,
  `setLimit` for `[shell] history_size`, `entries()` a snapshot to move through.
- `cmdline.go` — the command line's logic (`:` and Alt+X, `command_line`; the header comment has
  the rules). `cmdArgv` is `program -i +m -c script` (bash and zsh, POSIX family; fish `-i -c`; an
  unknown shell `-c line`), the script a constant (`cmdBashScript`, `cmdPOSIXScript`,
  `cmdFishScript`) that goes back to `TWIN_DIR`, checks it is still fd 3 (`-ef /dev/fd/3`) and evals
  `TWIN_LINE`; `cmdEnv` adds `TWIN_COMMAND=1` (`cmdVars` are the three variables `shellEnv` and
  `menuEnv` drop from what a command's children get). With `[shell] pause` the whole runs under
  `cmdPauseScript`. `m.cmdDraft` keeps the text across Esc; `cmdTarget` is the folder the line was
  typed for, and `runCmdline` refuses it if the active pane shows another. `cmdCd` / `cdTo` move the
  pane for a plain `cd`. `recordCmd`, `historyFailed` (first failure a toast), `cmdRefusedMsg`.
  `cmdlineOnTop` and `releaseToasts` hold an error or notice while the line covers the status bar
  (`m.toastHeld`, `m.noticeHeld`).
- `modal_cmdline.go` — `cmdlineModal`, a `statusView` dialog: a `textinput` with `cmdlineKeyMap`
  (no key that Twin or a shell gives another meaning, no `CharLimit`), the prompt (`cmdPrompt`), history
  snapshot, `note` (why the last key did nothing), `target`. Any key it does not know is ignored, so
  no action runs behind it; pastes the field would change or of several lines are refused. Tab
  completes or switches panes (`tab`). `modal_cmd_history.go` is `cmdHistoryModal`, the palette's
  Command History.
- `cmdline_complete.go` — Tab path completion (the header comment has the rules): `complete`
  reads the word with `wordAt` and `unquote`, `completionCmd` / `readCompletions` list the folder in a
  command (at most `completionMax`, opened `O_NONBLOCK|O_DIRECTORY`), and `completionMsg` is matched
  to the open line by request number, line, cursor and target, else dropped. A second Tab puts
  the first match in the line and lists them (`matchList`, the window kept by `compCycle.first`),
  starting a cycle (`compCycle`): Tab and Shift+Tab step while the line and cursor are the ones it
  made (`cycling`); any other key ends it.
- `cmdline_insert.go` — `insert_names` (Alt+Enter), `insert_menu` (Ctrl+X), `insert_dir`,
  `insert_other_dir`, `insert_paths`; with the line closed they open it first. `insertWords` takes
  `pane.targets()` after `checkSelection`, full paths on the trash and search results (`insertFull`,
  `shellBacked`), `insertWord` quotes as a name; `tryInsert` refuses a name the quoter refuses or a
  place where the shell reads no new word, whole, with the reason in `cmdlineModal.note`.
  `modal_insert_menu.go` is `insertMenu`, the one-key menu (`p P t T n`); a paste closes it
  (`pasteBelow`).
- `multiplexer.go` — splits in tmux and zellij (the header comment has the rules). `m.mux` is a
  `muxCache` of one `muxProbe` (`newMuxProbe`, `realMuxProbe`; tests set `noMuxProbe`): Twin is in tmux
  only if its `$TMUX_PANE`'s tty is its own, in zellij only if its session leader is a child of the
  session's server; both need `env -C`. `splitPlan(always)` is the plan for Ctrl+O and F4 (`[shell]
  split = "auto"`) or for `shell_split` and `edit_split`; `splitPlan.start` runs the program as
  `env -C DIR ... PWD=DIR PATH=… /abs/argv0 …` in a new pane (`envWrapped`; the program found by `absoluteLookPath`, the probe's `lookPath`, over PATH's absolute entries, and PATH set to `absolutePATH` of Twin's), never through a shell, and refuses a tmux argument ending in `;`.
  The real tmux tests re-execute the test binary in a pane (`reportMux`, `multiplexer_test.go`, handled first in `TestMain`).
- `cwdfile.go` / `shell_init.go` — cd-on-exit. `main.go`'s `parseArgs` (`Main` is the program's entry, called by `cmd/twin-fm`) (std `flag`: `--cwd-file`,
  `--shell-init`, `--version`, `--help`; `TWIN_CWD_FILE`, absolute, unset in Twin's own environment)
  gives `cliOptions`. After `runTwin`, `writeExitDir` writes `exitDir(final)` (the active pane's folder,
  `backDir()` on a `nestedSource`) into the file: new `O_EXCL` 0600, or an existing one only if empty,
  regular, the user's and with one link, opened `O_PATH|O_NOFOLLOW` first. `shellInit(shell)` returns
  the constant `tw` function for bash, zsh or fish, which reads the folder as data and never evals it.
  `survivingQuit` (`main.go`) catches SIGQUIT while Twin runs, so Ctrl+\ meant for a command in its
  process group does not kill Twin.
- `mouse.go` — the mouse (`[view] mouse`, `viewConfig.mouseOn`; the header comment has the rules).
  `m.hitTest(x, y)` is pure: it says what is under a cell from the same numbers `View` draws by
  (`pane.boxSize`, `bars`, `borderText.placement`, `keyBarHints`); `updateMouse` acts on it.
  `pane.entryAt` maps a cell to an entry (Brief mode through `briefCellWidth`). `clickMemo`
  (`m.lastClick`) tells a double click, timed by `m.keyClock`, and its `press` (a `pressMemo`) is
  what a drag starts from, kept in a `Session` only (`drag_screen.go`); a quick second click on anything
  but an entry is ignored. `clickMemo.tried` (set only by a session's `dragTriedMsg`) makes the
  click after a press that became a drag attempt a click of its own on an entry or in a list, the
  first of the next double click, and leaves it ignored where a second click is ignored (the key
  bar: clearing the click's time instead would run a key twice). A dialog opts in with the optional `clicker` (`click`) and `scroller`
  (`scroll`) interfaces, and only the top one gets events, inside its box. Questions
  (`confirmModal`, `asyncConfirm`, `inputModal`, the conflict dialog) implement neither, so no
  click answers one. A path click does nothing on a `nestedSource` (trash, search results).
- `drag.go` — which files a drag out of a `Session`'s window takes (the header comment has the
  rules and the risk that stays: the receiver opens the paths later); `twin-fm` never asks. A drag
  only ever offers a copy, and Twin changes nothing for it. `m.dragAt(col, row)` is pure and gives a
  `dragPlan` or a refusal (`ErrNothingToDrag` off an entry or under a dialog): the entry pressed, or
  the selection (`targets()`, at most `dragMax` selected) when it is selected. It needs the press
  (`pressMemo`): the left button without Ctrl, Shift or Alt, the same file and the same selection
  as at the press, both on the screen for long enough by then (`drag_screen.go`).
  `dragSource` takes the local filesystem and search results, not the trash. `dragPlan.check`
  runs in the command: the folder and each file still the ones listed (`listedDir`, `checkResult`,
  `checkOnDisk` through an `O_PATH` descriptor), not on a filesystem of `kernelFS` or in `/dev`
  (`notKernelFS`), and a link only while every step of its way stays beneath the folder listed or
  searched (`linkInside`: `openBeneath`, `openat2` with `RESOLVE_BENEATH|RESOLVE_NO_MAGICLINKS`
  from the folder's descriptor; an absolute link never, and no link without `openat2`) and it ends at
  the kind of file listed. Never decide it by comparing resolved paths: `/proc/self/cwd` leads
  elsewhere for the receiver. One refused entry refuses all. The note (`dragNote`, `linksNote`) gives
  the count, how many are out of view or left out, and the links with their targets. `dragAskMsg` is
  the question on the loop, `dragTriedMsg` the host's word that the press became a drag attempt
  (it sets `m.lastClick.tried`), `dragStartedMsg` its word that the drag began (it forgets
  `m.lastClick`); `dragNamed` marks an error whose text names the action already.
- `drag_screen.go` — what the user saw as they pressed (the header comment has the rules). In a
  `Session` only (`onScreen.on`), `m.syncScreen` compares each row in view and each pane's selection
  (up to `dragMax`) with the last message's and gives what changed a `changeMark`: the time, and,
  once the session publishes the frame (`screenSeen.published`), its `Seq`. The host reports each
  frame drawn (`Session.Painted`, `paintLog`); a click is queued as a `stampedClick` whose
  `clickStamp` says when it was sent and the last frame on the screen for `dragRowGuard` (0.5 s) by
  then. A drag needs the marks of its row and selection `settledAt` that stamp. As states are
  compared, a new way to move rows or to change a selection needs no hook. Tests that press on a
  model use `hostClick` (`drag_test.go`).
- `menu.go` — the user menu (F2; the header comment has the rules). `menuEntry` is a `[[menu]]`
  entry, checked by `checkMenu` (errors read `menu[N]`). `parseMenuCommand` splits a command into
  text and placeholders with a quote-state scan and, for a command with a placeholder, refuses
  `menuRefused` / `menuRefusedWords` (`refusedIn`): defence in depth, not the protection.
  `expandMenuCommand` writes `"${N}"` references for each placeholder occurrence and returns the
  values, which never enter the command text; `menuArgv` makes `/bin/sh -c` of it, under the
  constant `menuPauseScript` when pausing. `menuName` always puts `./` before a name; `menuEnv`
  (also the shell's and plugins') keeps only PATH's absolute entries (`absoluteEnv`: `absolutePATH`, `defaultPATH` when PATH is unset; also what `runWith` with a nil env and open.go's `startDetached` give a program) and drops `CDPATH`. `menuApplies` is the `when` and placeholder check; `runMenuEntry` takes the
  values from the pane and, with `confirm`, asks through an armed `confirmModal` (`keyGuard`);
  `menuRunCmd` checks `dirID`, the other pane's when the command has `%D` (`menuContext.otherID`), and
  `unchanged` right before running through `runWith`, and again as its `recheck`.
- `modal_menu.go` — `menuModal`, the F2 list of the entries that apply, a `paneView`.
- `plugin.go` — plugins (the header comment has the rules): `pluginEntry` is a `[[plugin]]` entry
  (`name`, `title`, `help`, `program` argv, `when` as the menu's through `checkWhen`, `timeout`
  seconds 1–120, `sources` "local"/"any", `terminal`: no `timeout` with it), checked by `checkPlugins` (errors read `plugin[N]`;
  title, help and when must be `pluginText`: no control, Cf or unsafe character).
  `pluginActions` makes each the action `plugin.NAME` (`pluginPrefix`, group `groupPlugins`, keys only
  from `[keys]`; `config.actions()` appends them to `defaultActions()` as its base list, an unknown
  `plugin.*` name is an error, and `dottedKeys` explains an unquoted `plugin.NAME` that TOML read as a
  table), enabled by `pluginApplies` with `pluginNeeds`. The palette, help and key bar draw titles and
  help through `safeText`. `m.runPlugin` refuses a pane `pluginPaneOf` cannot describe and a lost
  selection (either pane), and builds the `pluginRun` (request, folder, the entries to re-check,
  `targets`: the two panes as `pluginTarget`s) in Update; a terminal plugin goes to
  `pluginTerminalCmd`, else `pluginJob` (`jobPlugin`, "plugin", no paths, `dest` the folder) runs `runPluginProgram`:
  `preparePlugin` (shared with terminal plugins: `pluginPrepared` dir, prog, body) does
  `unchanged` / `checkResult` of each entry, `openRunDir`, real_dir by `pluginFolderPath` of the
  opened folder (the other pane's opened against its `dirID`; "" for " (deleted)"),
  `openPluginProgram` (`pluginLookPath`, `O_PATH` following symlinks, `checkPluginProgram`: regular,
  executable, the user's or root's, not group/other-writable; `pluginChecked` is the tests' seam), run
  as `/proc/self/fd/3` (the checked descriptor in `ExtraFiles`, argv as configured, no shell),
  `pluginEnv` (menuEnv without PWD/OLDPWD, `PWD`, `TWIN_PLUGIN_API`), own process group,
  `pluginLimits` through `pluginLimit`, killed at the timeout, on cancel or past `pluginOutputLimit`
  (`killGroup` only while the leader is not reaped); once the leader exits, `waitExit` (waitid
  `WNOWAIT`) and the group is killed before `cmd.Wait` reaps it; `exec.ErrWaitDelay` (a program that
  left the group holds the output) has its own message. A cancel is `cancelLine`. stderr is kept by a
  `tailBuffer` and added by `withStderr` on failure. `pluginRequestMax` (8 MiB) is a variable.
  `replied` turns a reply into the `pluginDoneMsg` (notice, error lines, the refused fields' lines,
  `moves`), whose `apply` runs `m.applyMoves`, shows the notice and its notes (`m.notify`) and
  reports the error; `ran` (a terminal plugin) also rereads both panes. `pluginEnv` drops an
  inherited `TWIN_REQUEST_FD` / `TWIN_REPLY_FD`. Non-local panes run in
  `pane.backDir()`. Twin never does a file operation on a plugin's say. Tests run the test binary as
  the plugin (`fakePlugin`, `TWIN_FAKE_PLUGIN` in `TestMain`, `plugin_test.go`).
- `plugin_contract.go` — the JSON contract (`pluginAPIVersion` 1, frozen; the header comment has
  the rules, DOCUMENTATION.md "Plugins" documents it): `pluginRequest` (`active`, `other` or null),
  `pluginPane` (source kind from `pluginSourceKind`, `folder` or `folder_location`, `real_dir`,
  `cursor`, `selected` = `selectedFiles()`, `targets` = `targets()`), `pluginFile` (`path` only for an
  OS path, else `location`), `pluginLocation` (separate fields, never a string to parse: sftp
  `server` + `path`; archive the `archive` chain + `member`, `server` when the outermost is on SFTP),
  `pluginLocationOf`, `pluginPaneOf` (pure), `checkUTF8` (a name that is not UTF-8 refuses the run),
  `parseReply` (one object, `version` required, unknown fields ignored, `notice` and `error` cut by
  `pluginReplyLines` / `pluginReplyRunes`; empty output is no reply). Size, mode, mtime are lstat's.
  The reply's moves, additive fields of v1, kept as `json.RawMessage` and read by `replyField` in
  `moves` (a wrong JSON type is that field's refusal, `replyTypeError`, not the reply's): `focus`
  (`replyFocus`), `select` (`replySelect`, mode set/add), `goto` (`replyGoto`, absolute local path,
  optional `name`), each a `replyList` (an object or a list), and `reload` (active/other/both);
  `pluginReply.moves(other)` is the pure check
  giving `pluginMoves` (a `paneMoves` per request pane, `replyActive` / `replyOther`) and an error
  per refused field (`replyPane`: "other" only when sent; at most one per pane; a goto refuses
  focus/select of its pane and drops its reload; `checkReplyName`: `checkFileName` and no U+FFFD).
- `plugin_reply.go` — the moves applied (the header comment has the rules): `pluginTarget` (pane id,
  source, folder, `dirID`, `sent`, and what the next key acts on: `cursor`, `selected`, `lost`;
  and where the keyboard was: `active`, `panel`; `m.targetOf`) and `stillOn` (same source, path and folder identity), `m.shownPane(id)` (a hidden tab
  is gone). The rule: a focus, select or goto applies only if the user gave Twin no input since the request.
  `m.inputs` counts it in one place, `route` (`userInput` in update.go: key presses but marked repeats, clicks, the
  wheel, pastes; `TestUserInputCounts` knows every message type of Bubble Tea), and `pluginTarget.inputs` is its
  value at the request (`pressedSince`). Under it `m.changed` still compares the state, for what changes without
  the user: a modal, a quick search, the cursor or selection, the pane with the keyboard (side panel included), a
  pane `leaving()` for a folder that is not the reply's own goto (`pluginTarget.going`). `m.holdsFocus` is both; do not
  loosen either. Panes are known by id (`swap_panes`). A reload still applies, but not to a leaving pane.
  `m.applyMoves` is `checkGotos`, then `doMoves`. `checkGotos`, before any move, drops a goto (`logNotice`,
  and a note where the user should know) unless its pane is `stillOn` and `userMovedOn` finds both panes of the request as
  those rules want them; `doMoves` does the focuses and selects (stale: `logNotice`), stamps
  `pluginMoved`, then asks for the gotos (`gotoMove`: `loadDirectoryCmd(localFS{}, …)`, its listing marked with a
  `pluginGoto` in `directoryLoadedMsg.byPlugin`). `m.heldGoto` checks it all again when the listing lands, plus the
  pane's `loadSeq`, against `pluginGoto.expect`: the two panes as the reply left them, shared by its gotos
  (`landed` updates it), and drops one later than `pluginGoto.until` (`pluginHoldMax`); under a hidden tab it
  clears `pending`, so the tab is read when shown. A focus, select or goto that applies sets
  `m.pluginMoved` (by `keyClock`, read once the moves are done); for `pluginMoveGuard` (0.5 s) `action.do` refuses the
  `pluginGuarded` actions (copy, move, trash, trash_ask, delete_permanently, rename,
  multi_rename, pack, user_menu, chmod, chown, and every `plugin.*`: `isPluginGuarded`) with
  "press again" (`pluginJustMoved`, `pluginHeldNotice`), and the places that choose the work
  check again through `m.pluginHeld` (`openUserMenu`, `runMenuEntry`, `runPlugin`,
  `chmodTargets`, `chownTargets`). After a
  terminal plugin `m.startMoves` lists the shown panes again, each in its own command: those the moves need
  (`pluginMoves.needs`: a pane's own, both for a goto) through a `relisting`, which gathers them for
  `pluginRelistedMsg`; its `apply` checks the gotos, installs the listings, then does the moves and the notice. A pane
  with a goto is reread only if it stays (dropped, held or not listable). It first waits (`pluginMovesMsg`) while a needed pane
  has a listing on its way, and rereads another such pane later (`rereadCmd`, `rereadLater`: `paneRereadMsg`, which after `pluginHoldMax` asks anyway unless the pane is leaving): no reread or `reload` calls a pane back. Either wait ends after
  `pluginHoldMax` (5 s): every move dropped (`dropHeld`). `pane.entryNames` indexes the pane's entries once a
  reply (`find`: exact name among `files`, else twice, hidden or missing), for `focusNamed` and
  `selectNamed` (a new map; a `set` that picks clears `selectionLost`, an `add` never does, a set to
  nothing over a selection sets it).
- `plugin_terminal.go` — terminal plugins (`terminal = true`; the header comment has the rules):
  `pluginTerminalCmd` runs `preparePlugin` in a command, then `execPlugin` (tea.Exec; tests stub it,
  and the default panics in tests) runs a `pluginExec` (a `tea.ExecCommand`): the request in a sealed
  memfd on fd 3 (`requestFile`, else `unnamedFile`), the reply pipe's write end on fd 4, read as it
  comes into a `cappedBuffer` (`pluginOutputLimit`, then the group is killed; `endReply` waits
  `pluginWaitDelay` for its end, `held`: an error, the reply not applied), the program as `/proc/self/fd/5`; stdio the terminal;
  its own process group, the foreground one when Twin's is (`foregroundTTY`; `Foreground`, `Ctty` the
  terminal's descriptor in Twin, since the child sets it before moving its descriptors; `giveBack`
  deferred before `Start`, so a failed exec gives the terminal back, and its error is Run's when
  the program succeeded),
  RLIMIT_CORE 0 only, no timeout; `waitExitStopped` (WNOWAIT, a stop is taken and the group
  continued, past `pluginStopsMax` killed), the group killed before the reap, `takeTerminal`
  (TIOCSPGRP with SIGTTOU blocked on a locked thread); `pluginFlush` (flushInput) after. `done`
  makes the `pluginDoneMsg` with `ran`. Tests: `stubTerminal`, the fake's `term*` modes, and a
  real pseudo-terminal session (`termhost`, `TestTerminalPluginTakesTheTerminal`: stdin
  /dev/null, the terminal on another descriptor, a plugin whose exec fails, then one that runs).
  In a session `pluginExec.runHosted` runs it through `terminalHost.run` with the same `command` (request,
  reply pipe and checked program as descriptors, run as `/proc/self/fd/5` by the trampoline); Twin keeps
  the pipe's read end, with the same cap and `endReply`. `pluginRun.recheck` (plugin.go) looks again, once the
  terminal is open, at the entries, the folder and its real_dir, the other pane's folder and the
  program's mode and owner, and refuses, never rebuilding the request. A reply counts only from a plugin that
  ended with success with its terminal still open (`closed`). Tests: `plugin_session_test.go`.
- `find.go` — Find files (the header comment has the rules). `findSpec` is what to look for
  (`compile` gives a `findMatch`); `runFind` runs `fd`/`fdfind` (names) or `rg` (content) when
  `lookTool` finds them, else `walkFind`, a walk on the `fdwalk.go` helpers. Programs start through
  `startTool` with an argv, never a shell; `TestMain` stubs both, so no test depends on what is
  installed. `findOutput.take` re-checks every path they print (below the folder, depth, name,
  hidden, mount) and `folderResolver` opens a result's folder from the top without following a
  symlink. Results stop at `findMaxResults`.
- `search_source.go` — `*searchSource`, the results of a find as a source: a comparable pointer, so
  `==` tells searches apart; it is `localBacked` and a `nestedSource` (left at its top, back to
  `pane.back`). Each result keeps its folder's identity; `List`, `Open` and `checkResult` go
  through `folderResolver` and drop a result whose folder changed. `file.Shown` is the path a
  result shows. The search runs in a goroutine (`produce`), `next` collects it into a
  `findBatchMsg` about every `findTick`; its `apply` adds the results and reloads the panes on
  them, and stops a search no pane holds or has asked for (`pane.pendingSrc`; `m.searches`
  lists the running ones). `trashFoundJob` trashes results as one job, reporting
  `trashDoneMsg.parts` (one per folder) so the undo entry is one; `reselectFound` selects the kept
  items again. `modal_find.go` is the dialog (`findModal`).
- `ssh_hosts.go` — the hosts of `~/.ssh/config` for the connect dialog (the header comment has the
  rules; `/etc/ssh/ssh_config` is not read). `m.loadSSHHosts()` numbers a read (`sshSeq`) and
  returns `sshHostsCmd`, which runs `readSSHHosts(home)` in the command; `sshHostsMsg.apply`
  stores `m.sshHosts` (`sshHost`: `Name`, and `HostName`, `User`, `Port` for display only) and
  `m.sshDropped`, and reports an error once (`m.sshErr`). Parsing follows ssh's readconf
  (`splitSSHLine`, `splitSSHArgs`; each Host argument one case-sensitive pattern,
  `matchHostPatterns`, a linear `globMatch`); `Include` is globbed (`dotSkipped` as glob(3)),
  relative to `~/.ssh`, depth `sshIncludeDepth`, cycles by device and inode; each path is
  stat'ed, opened `O_NONBLOCK` and read only if regular, up to `sshConfigMax`. Caps
  (`sshConfigFiles`, `sshHostsMax`, `sshSettingsMax`, `sshPatternsMax`, `sshMatchBudget`,
  `sshErrorsMax`) are reported once each. `usableSSHHost` drops a name that could not be an
  ssh host argument (leading `-` or `ssh://`, `sshRefusedChars`, whitespace, control, Cf or
  `unsafeRune` characters, not UTF-8). Missing config: an empty list, no error.
- `ssh_transport.go` — the system `ssh` as the SFTP transport (the header comment has the rules;
  Twin never sees a password or accepts a host key). `[ssh] program` is `sshConfig` (`check`,
  `program()`). `sshTarget` (`host`, `user`, `port`; comparable, `check`, `label`,
  `identity` = `-l`/`-p`) comes from `parseSSHTarget` (`[user@]host[:port][/path]`, `host:path`).
  `sshArgv` is `ssh -o BatchMode=yes` + `sshCommonOptions` (ControlMaster=auto, ControlPath
  `DIR/%C`, ControlPersist=60, ServerAlive, ConnectTimeout) `[-l][-p] -s -- HOST sftp`;
  `sshLoginArgv` (`-f -N`) is what `m.connectInTerminal(paneID, target, dir)` runs through
  `execProcess` (`sshLoginMsg` connects again); `sshExitArgv` is `-O exit`. `sshControlDir` is
  this process's `$XDG_RUNTIME_DIR/twin/ssh/PID` (else `$TMPDIR` or `/tmp` `twin-UID/ssh/PID`),
  every level `ownDir`/`checkOwnDir` (0700, the user's, no symlink), only `safeControlPath`
  characters, within `sshPathMax`. `startSSH` runs it in its own session with our own pipes
  (`sshProc`: `kill`, `failure`, `lost`; stdout counted by `rxCounter`, whose `watch` cancels a
  listing past a byte limit), stderr in a `cappedBuffer`. `sshFailure` turns exit 255 with
  `sshNeedsTerminalSigns` into `errSSHNeedsTerminal`. `sshConn` (target, program) has two `linkSlot`s,
  `linkMain` and `linkList` (listings only, one at a time under `listMu`, so the `rxCounter`
  byte watch counts the listing alone); `link(slot, redial)` dials a slot under its `dialMu`
  (`sshDialTimeout`, the watchdog's `Stop` checked); `do(ctx, slot, redial, limit, …)` / `on` run a call
  with an idle watchdog (`sftpTimeout` of silence, put off while `rxCounter.lastRead` moves),
  a limit in all (`sftpCallLimit`, `sftpReadLimit` by `sftpMinRate`, `errSFTPTooSlow`) and the
  context (`sftpCancelGrace` after it ends), each taking the link down so the call returns; a
  timeout or a lost link (`lostConnection`, `errSFTPLost`) takes the link down via `broken`;
  only `List` redials, so Ctrl+R reconnects; `transportError` tells the connection's errors
  from the server's answers; `close`). `addMaster` refuses after `closeAll`. `sshRegistry` (`m.sftp`, shared by the model's copies):
  `newSource`, `adopt`, `find`, `adoptedSources`, `drop`, `count`, and `closeAll` (from
  `runTwin`: close all, `-O exit` each `sshMaster`, remove the folder). Tests: `TestMain` runs
  `fakeSSH` (`sftp_fake_test.go`) when `TWIN_FAKE_SSH=1`: the test binary as ssh, argv logged,
  pkg/sftp's request server over a folder, with failure and lying modes (`fakeServer`).
- `sftp_source.go` — `*sftpSource` (`conn`, `label`, `home`; the header comment has the rules):
  an `importSource`, `uploadDest` (upload.go), `statSource`, `spaceReporter`
  (statvfs@openssh.com), `nestedSource` (`Leave` at `/` → `pane.back`) and `jobKeyer`
  (`sftp://label/path`); not a `dirIdentifier`, not an `exactSource` (never cached), not
  watched. `List` keeps `listedName` entries once each (`sftpListMax`, `sftpListBytes`) and
  `readLinks` (`sftpLinkMax`, a few workers, within `sftpListDeadline` with the listing) fills
  link targets, folders and broken links and reports links the connection kept it from;
  `Open` is `OpenContext` (a `contextOpener`, reached through `openIn(ctx, src, path)` in `source.go`, used
  by the import engine and `previewRequest.open`, so a job's or a preview's cancel ends a read
  under way) and checks regular before and after (`sftpFile` reads at most `sftpReadMax` per
  call). The
  model: `m.connectSFTP(paneID, target, dir)` (`m.startSFTP` also says whether it connects; shares an adopted connection, else
  `sftpConnectedMsg`, which adopts it, records the target with `m.rememberRemote` and loads the pane); `offerSFTPLogin` opens an
  `sftpLoginOffer` (a `confirmModal` per target, `openBelow`) for `connectInTerminal` on
  `errSSHNeedsTerminal`, from a connect or from `directoryLoadedMsg` of an `*sftpSource`; the dialog that connects is
  `modal_connect.go`; `syncConns` (after every message, in `Update`) closes connections no
  pane, tab (or archive entered from it: `enteredFrom`), pending listing, plan (`m.planning`, set by `transfer` for
  a source or destination that is not local, cleared by
  `transferPlannedMsg`), conflict dialog (its `src` or `dst`) or job (`jobSpec.sources`, `jobManager.holds`) holds. The header
  draws `label:` and the path with the remote home as `~` (`pane.breadcrumb`). A reload that fails
  for the connection (`transportError`) sets `directoryLoadedMsg.keepShown`, and
  `applyListing` keeps the listing shown.
- `sftp_write.go` — what an SFTP pane changes on the server (the header comment has the rules
  and the weaker guarantees: by path, look then act). `s.call(ctx, f)` runs a client call on
  the main link (redialled), `s.opErr` words a server's error with `host:path`, `s.lstat` /
  `s.exists` look without following, `s.resolveFolder` (REALPATH, then a folder) is where an
  operation starts, `s.checkFolder(ctx, p, was)` the look right before each act in a folder (a
  folder, not a link, the same `folderState`: mode and owner, and REALPATH gives `p` back;
  else a `*folderChangedError`, `errFolderChanged`, `changedFolder`), `checkRemoteName` is
  `checkFileName` without a backslash (`errBackslash`), `listedStill(was, now)` is the check against a listing
  (type, permission bits and owner, and but for a folder size and mtime to the second),
  `unsupported(err)` is SSH_FX_OP_UNSUPPORTED. `s.mkdir(ctx, dir, name)` (from `createFolderCmd`,
  no undo), `s.rename(ctx, f, listed, name)` (from `renameJobIn`, plain RENAME after a look,
  `errNameTaken`, no undo), `s.deleteFiles(ctx, dir, listed, files, prog)` (from `deleteJobIn`:
  a `remoteDeleter`, bottom up, each folder listed again with `List`, links removed
  as links, RMDIR only when empty, `sftpDeleteMax`, `importMaxDepth`, cancel between entries,
  never into a folder that is not `folderGuarded`: `errLeftToOthers`). The safe-path rule
  (OpenSSH's): `safePath(folders, uid)` / `folderGuarded` are pure (table-tested in
  sftp_safe_test.go), `s.pathSafe(ctx, dir)` LSTATs every folder from `/`, `s.uid(ctx, dir)` is
  learnt by `learnUID` from a `.twin-uid-*` file Twin makes (`uidProbe`; CREATE|EXCL, FSTAT of
  the handle, removed while still that empty file) in the home or else `dir`, never the home's
  owner (cached per connection on the source: `userMu`, `userUID`, `userKnown`; else
  `errNoUser`). `s.workFolder(ctx, dir, listed, what)` is where delete (`askRemoteDelete`, and
  again `deleteFiles`), rename and uploads (`planUpload`, and again `uploadBatch`) start. It
  returns the real path and refuses three cases:
  - the real path is not `listed`, the pane's `realDir` (`errElsewhere`; `errFolderUnknown` when
    `listed` is ""). `listed` reaches the jobs through `deleteJobIn`, `renameJobIn`,
    `planTransferInto` / `transferPlannedMsg.destReal` / `conflictModal.destReal` /
    `transferJobTo`, which also key their jobs by it;
  - the path as written is not safe (`typedSafe`: walked from `/` by LSTAT, every folder
    guarded, an entry in a folder others write to the user's or root's, each symlink read and
    its target walked the same way, `typedSafeHops`, ending at the real folder);
  - the real path is not safe (`requireSafe`: `errUnsafePath`, `errNoUser`).
  `m.askRemoteDelete(p, s, trashKey)` is
  Shift+F8 and Trash (F8, Delete) on an SFTP pane: a command checks the path and
  `remoteDeleteAskMsg` reports the refusal or opens, with `openBelow`, a `confirmModal` that says
  there is no trash or the `asyncConfirm` "No trash on HOST: delete for good?" (the source is held
  in `m.planning` meanwhile).
- `upload.go` — the upload engine (the header comment has the rules and what a partial batch
  leaves): `planUpload(from, files, dst, destDir, listed)` is `planBatch` for a remote destination
  (`planTransferInto` calls it; `workFolder`, then LSTAT of each name in the real folder;
  `fileConflict.Existing` from it, carried by `fileConflict.overwrite()` as
  `transferItem.existing`), `uploadBatch(ctx, items, s, destDir, listed, prog)` the batch, run by
  `transferJobTo` on `routeUpload` (a `jobCopy` keyed by the real remote folder and names,
  holding the connection). An `uploader` walks the local items by descriptor
  (`openTop`, `statIn`, `openChild`, `openFile`, `onMountAt`, `descend`, `treeSize` for the
  totals); `u.check(dir)` is `checkFolder` against `u.folders` (the destination resolved by
  `resolveFolder`, then each folder found or made) before every act in a folder. A file goes to
  `.twin-up-*` (`uploadTemp`) in the folder's staging folder (`stageFor`: the folder itself
  when the batch made it, else a `.twin-up-*` folder made 0700 and checked, `u.stages`,
  removed by `removeStages`) opened CREATE|EXCL, 0600 by fsetstat at once, written through
  `conn.on` on its link, fsync@openssh.com if offered (`uploadCaps`), chmod `Perm()` by handle,
  looked at, Chtimes by path and checked by fstat (`errTimesElsewhere`), closed, then `place`:
  when free a LINK with hardlink@openssh.com (`dropSecondName` removes the temporary name; not
  for symlinks) or a plain RENAME (`errAppeared`), else `plannedStill` / `errNotOlder` /
  `errAlias` (`mine`, by path) and posix-rename@openssh.com (`errNoPosixRename` without it).
  Folders by MKDIR (`makeDir`, 0700 while filled, `uploadFillMode`; merge only into a real
  folder: `errUploadNotDir`), mode and time at the end (`finishDir`; a folder left 0700 is named
  in the error); merges only into `folderGuarded` folders (`errUploadUnguarded`); links by SYMLINK
  (`errUploadNoLink` when unsupported). `removeTemp` removes a temporary only while it is what the batch wrote. A
  transport error stops the batch. No undo. The fake's write side (`sftp_fake_test.go`) behaves
  as OpenSSH's server (REALPATH resolves links), with `noposix`, `nohardlink`, `nosymlink`,
  `failwrite` and `renamereplaces` modes, and `TWIN_FAKE_SSH_RACE` (`fakeSSHRace`), a race of
  another user of the server run once before a chosen request (sftp_race_test.go). A remote
  job's `dest` is `host:/dir` (`s.where`), so `activePaths` never takes it for a local path.
- `open.go` — Enter on a file. `openRule` is one `[[open]]` entry of the config, checked by
  `checkOpenRules` (errors read `open[N]`); `pickOpener` returns the first rule matching by name
  and by `detectMIME` (gabriel-vasile/mimetype on the first 3 KiB, read lazily); `argv` puts the
  path in for `{}`. `launch` (`startDetached`; tests stub it) starts a program in its own
  session with stdio on `/dev/null` and waits `launchGrace` to report a quick failure, which
  `explainExit` describes for `xdg-open`. A rule with `terminal = true` goes through
  `runInTerminal` instead.
- `commands.go` — `tea.Cmd` constructors that perform actual I/O (`readHead` and `readLimited(ctx, r, limit)` read the start of a file, cut at a character; filesystem ops, clipboard through `writeClipboard`,
  also stubbed in tests) inside a returned
  closure and report results via a message type. Each result
  type sits next to the command that returns it (`fileDeletedMsg` in `commands.go`, the result of a delete job).
  Follow this pattern for new I/O: never mutate model state directly from a command closure —
  return a message and give it an `apply` method.
- `msg.go` — only the `result` interface: `apply(m *model) tea.Cmd`, a value receiver, called
  by `Update` for every result. `msg_test.go` fails for any `XxxMsg` struct in the package
  without a value-receiver `apply`, so a new result cannot be forgotten.
- `fs.go` — local filesystem helpers with no Bubble Tea dependency: `readDirectory` (the raw
  entries of `localFS.List`, symlinks resolved: the folder opened once `O_DIRECTORY`, read by
  `getdents`, each entry a statx relative to its descriptor (`describeEntry`, `statxNul`); from
  `listParallelMin` entries a `dirLister` hands `listChunk`s to `listWorkers` while it reads, and
  `assembleListing` puts them back in the order read; `readDirectoryID` also gives the identity of
  the folder opened, which `localFS.ListID` (`identifiedLister`) hands to `listCmd`: the listing's
  `dirID` is that folder's, and one swapped while read is said and not `complete`; `entryFiles` is
  the same by path for a few entries found elsewhere), the copy/move plan (`planBatch(from, files, destDir)`, which refuses a batch with two equal destination names, as
  `transferBatchAt` does; for a source that is not `readsLocal` it checks names with
  `checkImported` instead of the identity and same-file checks, which look at OS paths), `getMountedDrives` (returns an error; reads
  `mountsFile`, `/proc/mounts` unless a test points it elsewhere, and `parseMounts` filters to
  `/media`, `/mnt`, `/run/media`), `getStandardPaths` (home + XDG-style user dirs for the
  favorites list). `fileID` (device, inode, birth time, change time) identifies a listed file:
  selection compares with `same`/`stillIs`, which ignore the change time; `unchanged(f)` is
  the check right before an operation and adds the change time when a birth time is missing;
  `changedSinceListed(name)` is its refusal message.
  `checkFolderName` validates a name typed for MkDir.
- `copy.go` — the copy engine; its header comment states what a failed or cancelled batch
  leaves. It also holds `openSource`, `fstatx` and `mountOfFile`. `copy_follow.go` is the
  following of symlinks (`symlinks = "follow"`: loop and mount checks, what is skipped and
  reported); `copy_options.go` is `copyOptions` (`follow`, `preserveOwner`, `verify`), the
  sha256 read-back and the owner handling. `transferFiles(ctx, items, destDir, move, opts, prog)`, `transferBatch` and `transferJobTo` all take `opts copyOptions` and have
  no default: callers pass `m.cfg.Copy.options()`, and undo and the trash copy-out pass it
  with `noFollow()`. `batchResult.notice` (owners not kept) reaches the user through
  `fileOperationMsg.notice` / `undoDoneMsg.notice` and `m.notify`. `transferBatch` is the same and also returns a `batchResult`: `placed`, the `placedItem`s (src, dst, id, replaced, srcDir, srcDirLink) that went through whole, and `merged`, the directories merged into existing ones, which undo cannot take apart): each file goes
  to a `.twin-copy-*` temp file and `place` renames it in; `checkTarget` re-checks the
  destination (never what the batch itself put there, `target.mine`, `errAlias`: a case
  alias on a case-insensitive filesystem; free: nothing may have appeared; approved overwrite: still the planned `fileID`,
  also its change time, so an entry added to or removed from a folder refuses it; `ifOlder`: the
  destination's mtime must still be before `srcMtime`, else `errNotOlder`; a `target` carries
  `ifOlder` and `srcMtime`)
  and `renameNoReplace` is `renameat2(RENAME_NOREPLACE)`, with a placeholder fallback where the
  filesystem lacks it. `progress` (`start`, `current`, `addBytes`, `addFiles`, `wait`) is how a
  batch reports and how the job engine pauses it (`wait` is the pause gate); `noProgress`
  implements it, and a `*job` is the real one. A move across filesystems copies and fsyncs each file, then removes the sources
  at the end only if `sourceState.matches` (the source and its copy unchanged; size and mtime
  within 2 s on `looseFS` types: vfat, exfat, FUSE, from `fsType`). `freeBytes` backs the
  free-space check, `ignoringEINTR` wraps syscalls that signals interrupt. A move or
  copy never walks into a mount point inside a source tree (`onMount`, `mount.go`).
- `fdwalk.go` — walking a tree by file descriptor (the header comment has the rules). A
  `dirNode` is a folder of a walk (parent, name, `fileKey`); a `dirHandle` is its open file
  plus its node and a label for messages: `fd()`, `path()`, `join`, `close`, `openChild`,
  `openFile`, `readNames` (reads the listing once: the offset is single use),
  `suspend`/`resume`. `openTop` and `openExact` open a folder the user chose by path;
  `openDir` / `openDirNamed` open a child with `O_NOFOLLOW` relative to a descriptor (delete.go
  uses them too). `dirOpener.reopen` reopens a folder from the top, checking each level
  against its node (`errFolderReplaced`). Past `fdDepth` (16) folders a walk closes the folders
  above it (`descend`, `resume`), so descriptors stay bounded. `copy.go` has the entry helpers
  `createTempIn`, `tempSymlinkIn`, `statIn`, `removeIn`, `readlinkIn` and `placeOwn`;
  `copier.writing` (the folders being written, in every mode) refuses a copy into its own source
  (`errFolderAgain`); `transferBatchAt` runs a batch into an open destination.
- `dirsize.go` — folder sizes (Space, `size_all`; the header comment has the rules).
  `dirSizing` is the pane's field `p.sizing`: one walk per pane, the other folders queued, each
  a `dirSize` (`fileID`, modification time, bytes, `sizeState`, `partial`/`over`). The walk goes by
  descriptor on the `fdwalk.go` helpers and runs in slices as commands (`dirSizeMsg`); each
  result is checked against the pane's `seq` and path, and a stale one closes its walk.
  `applyListing` calls `keepSizes` / `dropSizes`, which keep a size only for the same identity
  and modification time. `pane.hide()` (tabs) calls `p.sizing.stop()`, so a pane that goes out of sight or is closed stops its count.
- `tabs.go` — tabs per side (the header comment has the rules). `m.tabs[side]` is a `tabSet`:
  `saved` holds every tab of the side as `pane` values (nil with one tab) and `current`; the
  live shown tab stays `m.leftPane` / `m.rightPane`, and `saved[current]` is out of date while
  it is shown. Copy `saved` before changing it (`hiddenTab(id)`, `hiddenTabs`, `everyPane`; an
  older model shares the slice). Pane ids are never reused (`newPaneID`), so a result for a
  closed tab reaches nothing. `showTab` / `closeTab` call `pane.hide()`, which ends typing, drops
  the watch burst and the folder-size count and marks the tab `stale`, so `shownCmd` reads it
  again (`refreshCmd`) and `retargetWatch` watches the two shown directories only. A hidden tab
  takes only its own directory listings; `followRename` makes it follow a rename, `followRenames` many (each path moves once, by the rename of the original path it is or is below, so swaps work). `tabStrip` and
  `tabLabel` give the header's strip (levels in `spans`; drawn by `pane_header.go`). The state:
  `savedTab` (only the parts of the order that differ from the config, `savedTabOf` with the base
  `sortSpec`, `savedTab.spec`), `m.savedTabs` on quit, and `restoreTabs` / `restoreSide` at start
  (`isDir` is injected).
- `undo.go` — Ctrl+Z (the header comment has the rules). `m.undo` is an `undoStack` (replaces
  `m.lastTrash`): `entries` bounded by `maxUndo` (50), `waits` for `undoWait`. An `undoEntry` is
  data (`kind` `undoMove`, `undoTrash`, `undoMkdir`, `undoRename` or `undoLink`, `what`, `caveat` and the items) and
  `job()` makes the inverse `jobSpec`. An operation pushes its entry from its result's `apply`
  (`moveUndo` in `fileOperationMsg`, `trashUndo`, `mkdirUndo` in `folderCreatedMsg`); copy,
  permanent delete and undo push nothing. A rename pushes an `undoRename` (`renameUndo`), made into `renameBackJob`; a multi-rename pushes one with every item, made into `multiRenameBackJob` (all back or none). `undoDoneMsg.renamed` / `renamedDir` / `renamedDirID` let the panes follow the undone renames (`m.followRenames`). Links push an `undoLink` (`removeLinksJob`).
  `undoLast` asks, pops and runs the job. `moveBack` moves each item back with `transferBatch`
  (`NOREPLACE`, one batch per source folder); `openOrigin` returns a `dirHandle` and accepts the folder only if it is the one
  the items left (`placedItem.srcDir`, `srcDirLink`); `placedFile` checks `placedItem.id`;
  `removeNewFolder` is an identity check plus `rmdir`.
- `attrs.go` — Permissions and owner (palette only; the header comment has the rules). `checkChmod` /
  `checkChown` are the pure refusals (`..`, a symlink for chmod); `modeBits` (set, clear) is a
  change of a mode, `modeChange` one for files and one for folders, `resolveOwner` looks names
  up in the job. `changeAttrs` runs as `jobChmod` / `jobChown`: it opens the folder only if it
  is still `dirID` (`listedDir`), re-checks each target (`stillUnchanged`), opens every entry
  relative to its folder with `O_PATH|O_NOFOLLOW` and changes it through that descriptor
  (`fchmodat2` / `fchownat` with `AT_EMPTY_PATH`, with `/proc/self/fd` as the fallback). A
  recursive change is an `attrWalk` on the fdwalk helpers: prepare-then-apply folder order (the
  bits a chmod sets are set before the walk enters a folder, the bits it clears after its
  entries), a mount check (a target that is a mount point is refused alone, another mount
  inside is skipped and reported), chmod leaves symlinks alone and chown changes the link itself.
  No undo. `modal_chmod.go` is the grid dialog: `modeGrid` (12 boxes of `bitState`),
  `modeGrid.diff` gives only the boxes the user changed, `gridOf` / `gridOfOctal` fill it;
  `modal_chown.go` is the user/group dialog.
- `links.go` — symlink, relative symlink and hard link into the other pane's folder (`linkTargets`,
  `jobLink`; the header comment has the rules). `checkLinks` is the pure check (no folders for a
  hard link, one entry name each, no duplicates); the job opens both folders only if still the
  ones listed, makes each link with `symlinkat` / `linkat` relative to the destination's handle
  (never replacing: `errNameTaken`; hard links only on one device: `errOtherDevice`, without
  `AT_SYMLINK_FOLLOW`), computes a relative target between resolved folders (`relativeTarget`)
  and checks the result afterwards, removing the link again if it is not right. `createdLink`
  records each link made; `undoLink` in `undo.go` removes it only while it is still that link
  and never a file's last name.
- `pack.go` — Pack (Alt+F5, `pack`; the header comment has the rules): a **new** archive (zip,
  tar.gz, tar.zst, tar: `packFormat`, `packFormats`, `withPackExt`, `packName`,
  `defaultPackName`) of the active pane's targets in the other pane's folder; never an existing
  archive changed, never a taken name. `checkPack` is the pure check (`..`, `checkFileName`, two
  targets of one name); `packTargets` refuses a source that is not local or search results
  (`localFiles`) and a destination that is not local (`localOnly`). `packJob` (`jobPack`) runs
  `packFiles`: the destination only while it is `destID` (`errDestReplaced`), the targets' folder
  by `listedDir` (a search result's by `searchSource.openFolder`), each target `stillUnchanged`;
  `treeSizeAt` for the totals and, for a plain tar, `checkPackSpace`. The archive goes to a
  `.twin-pack-*` temp (`createTempNamed`), is fsynced, chmodded `0666 &^ umask` and placed by
  `placeOwn` (RENAME_NOREPLACE; `errAppeared` becomes `errNameTaken`), the folder fsynced. The
  `packer` walks by descriptor: symlinks as links, `errPackSpecial` (devices, FIFOs, sockets) and
  inner mounts (`onMountAt`) skipped and named, its own temp skipped by `fileKey`; a file whose
  size or mtime changed while read is `errPackChanged` and fails the whole pack; one whose content
does not match its size before it is read (`sizeHolds`: `errPackLonger`, `errPackShorter`, procfs
and sysfs) is left out; with nothing written (`packer.wrote`) no archive is made. `archiveWriter`
  is `packTarWriter` (GNU format for a non-UTF-8 name, hard links as link entries) or
  `packZipWriter` (klauspost flate). `packedMsg` notifies and refocuses the destination pane. No
  undo entry.
- `modal_pack.go` — `packModal`, the Pack dialog in place of the active pane (default name from
  `packFolderOf`: the folder searched for search results): the name field
  (drawn through `safeText`) and the format chooser (Tab/↑↓ between them, ←→ on the format; the
  extension follows), a `note` for a refused name (one the destination pane lists, `taken`).
- `rename.go` — rename in place (Shift+F6, Alt+R; the header comment has the rules).
  `renameTargets` opens an `inputModal` filled by `withValue` (cursor from `renameCursor`) for one
  target, and calls `multiRename(p, files)` (`multirename.go`) for two or more.
  `checkRename` is the pure check (`errRenameUnchanged`); `renameJobIn` runs `listedDir` (the folder
  must still be `dirID`; returns its resolved path) and then `renameLocal`, which works relative to `listedDir`'s handle and re-checks the
  entry (`stillUnchanged`), refuses a taken name with `errNameTaken` and renames with
  `RENAME_NOREPLACE`. Its `changed` argument is the advice text for an entry that changed. A name
  that finds the entry itself is a hard link (taken) or a case alias: `mustList` and `hasEntry`
  (replaced in tests) tell them apart, and `renameThroughTemp` renames a case alias through
  `.twin-rename-*`. `renamedMsg.apply` reloads every pane on the folder and pushes the undo entry
  from `renamedPlace`. Undo is `renameBackJob` → `renameBack` → `renameLocal` in the other
  direction, not the move-back path. `m.followRenames(paneID, src, dir, dirID, renames)` (old
  path → new path) is what rename, multi-rename and undo share: the panes on the folder reload
  with the cursor on the new name, `pane.followSelection` keeps renamed entries selected, a pane
  inside a renamed folder moves, and hidden tabs follow through `pane.followRenames` (`tabs.go`).
- `multirename.go` — multi-rename (the header comment has the rules). `renameRule` is what the
  dialog asks for; `compile` gives a `compiledRule` (`parseMask` → `maskPart`s, the regex), and
  `newName(f, i, folder)` makes a name (`splitExt`, `runeRange` counting code points,
  `applyCase`). `planRenames` returns a `renameCheck` per entry (`renameProblem`: same, invalid,
  duplicate, taken; `errMangled` for a non-UTF-8 name a rule would change). `multiRenameJob` opens
  the folder with `listedDir`, checks every entry and name first, and `renameBatch` renames
  relative to its descriptor with `RENAME_NOREPLACE`, free names first, a swap or cycle through
  `.twin-rename-*`; on a failure it puts back what it did, in reverse, and names what it could not.
  `multiRenameBackJob` is `renameBatch` the other way, in the folder opened by `openOrigin`.
- `modal_multirename.go` — `multiRenameModal`: the fields (`mr*` constants, `textinput`s plus the
  Regex box and the Case), the live table from the last rule that compiled (`refresh`, so it
  holds while a placeholder is half typed), `submit` (Enter only when `counts` finds no problem),
  and `layout` (`mrLayout`), which drops the optional parts to fit the box. Ctrl+M is the
  `multi_rename` action (`multiRenameTargets`).
- `jobs.go` — the job manager. `jobManager.add` takes a `jobSpec` (`transferJobTo`, `deleteJob` / `deleteJobIn`, `trashJob`, `chmodJob`, `chownJob`, `linkJob`, `packJob`; the kinds are `jobChmod`, `jobChown`, `jobLink`, `jobPack`)
  and returns the `tea.Cmd` that is the job; `m.startJob` is the entry for `Update`. The
  command resolves the job's paths (`jobpaths.go`), waits in `schedule` for a free slot (`[jobs]
  concurrency`, `setLimit`) and for every earlier unfinished job whose paths overlap, runs the
  work through `run`, and reports `jobDoneMsg`, whose `apply` logs the errors and reloads the
  panes. Pause is a gate in `progress.wait`; cancel is the job's `context`. One coalesced
  subscription (`listen` / `relisten`, `jobsTickMsg`) refreshes the view at most 10 Hz, with a
  1 s heartbeat for the throughput. Read the jobs through `list()`; `pause`, `resume`,
  `cancel`, `clearFinished` and `counts` change or count them. There are no nil receivers:
  `newModel` always makes a manager. `jobsStatus` is the status-bar line and `quitQuestion`
  the text of the question Quit asks while `counts` is not zero. `stop(timeout)` cancels all
  and waits; `main.go`'s `runTwin(ctx, m, stderr, opts...)` runs the program and calls it when
  `ctx` is cancelled by SIGHUP/SIGTERM (5 s).
  `jobScan` and `jobSync` are the kinds of Synchronize Directories; `jobSpec.from` is the other
  folder of a job between two, shown before `dest`. `jobIndex` ("read") reads an archive's
  index to enter it (archive_source.go). `job.release()` drops a job's `work`, `skipped` and
  `morePaths` once its command is done with them, so a finished job kept in the list holds
  nothing they captured (an archive's index).
  `jobSpec.morePaths` adds paths that take reading the disk to know: a trash job reports the
  trash directories it may use (`trashPlaces`), so a delete of a trash, or of a folder holding
  one, waits for it, and trash jobs into one trash run one after another. `trashJob` reports
  `trashDoneMsg`: `parts` (one `trashPart` per folder, for a trash of search results), `trashed` (pushed on `m.undo` as an `undoTrash` entry), and for items whose filesystem has
  no usable trash `noTrash` / `noTrashWhy` (`*noTrashError`s) / `noTrashErr`. `apply` opens the
  `asyncConfirm` "Delete for good?" for those, never for an ordinary error: only an
  `errNoTrashHere` (`errors.As` to `*noTrashError`) counts as no trash. Kept items are selected again.
  `jobSpec.undoWait` marks a job that pushes an undo entry (move, trash) or undoes one: `startJob`
  registers it with `m.undo.wait` and `jobDoneMsg.apply` ends the wait before the result pushes.
- `jobpaths.go` — `resolveJobPaths` turns a job's paths into `jobPath`s: the real path with the
  directories' symlinks resolved, plus an identity chain (device and inode of the path or its
  nearest existing directory, and of each directory above it), so a bind mount, a hard link or
  another case on a case-insensitive filesystem overlaps. `overlap` is the rule the queue uses.
  `sourceJobPaths(src, paths)` sorts a source's paths into local ones and opaque keys
  (`jobSpec.keys`, `virtualJobPaths`): a `jobKeyer` says which (an archive member is its
  archive's path joined with the member, so it overlaps a job on the archive; SFTP is
  `sftp://host/path`), another non-local source is `sourceJobKey` (type and path). An opaque
  key is never looked up on the disk and overlaps only other keys.
- `import.go` — the import engine (the header comment has the rules): a copy out of an
  `importSource`, run by `transferJobTo` (a `jobCopy`) through `importBatch` /
  `importBatchAt(ctx, items, src, dst *dirHandle, opts, prog)`. It lists each item's tree by
  `List` first (`scan`: `importNode`s; `importMaxDepth`, `importMaxEntries`, a listing that
  leads back above is refused), checks the free space, then writes with copy.go's helpers
  (`makeDir`, `createTempIn`, `tempSymlinkIn`, `placeOwn`, `checkTarget`). Names go through
  `checkImported`, two of one name in a listing are both refused, a file is read through
  `io.LimitReader(size+1)` and must be exactly its listed size, modes are masked to 0777 and
  the umask (`importMode`, `processUmask`, which `TestMain` fixes), devices, FIFOs and sockets
  are skipped, links are made with their listed target. A node keeps its name and parent
  (`rel()`); the batch is bounded by `importMaxEntries`, `importMaxPathBytes` and
  `importMaxBytes`; every call into the source goes through `guardSource` (a panic is the
  entry's error); a `listNote` is a notice, not a failure. No undo entry. A `streamSource`
  (optional, `openStream(ctx, prog)`) gives a `fileStream` (`at`, `unpacks`, `open(p, label)`,
  `close`): then `orderTrees` sorts the items and every folder's entries by the first stream
  position below them (`importNode.at`), files are opened through the stream, and
  `streamSkips` (the bytes unpacked past unchosen members) is added to the progress total.
- `archive_stream.go` — `tarStream`, the `fileStream` of an `*archiveSource` on a tar (a zip
  gives none; the header comment has the rules): holds the archive open (`archiveFile.open`,
  then `changed` before each member), one decoder (`decompressor`) moving forward, `skip`
  through unchosen members (progress, `prog.wait`), a restart for a member behind it (a hard
  link), at most `streamMaxRestarts` (8) per copy, past which a member is refused
  (`errStreamRestarts`), and `broken` / `brokenAt` after a decoder failure or panic, so
  members past the damage are refused at once. An empty member is never read.
  `streamMember` reads exactly the member's size.
- `delete.go` — `deleteFiles`, a delete relative to open directory fds (`openat`,
  `unlinkat`): it never follows a symlink, never enters a mount point, checks for cancel
  between entries and reports one error per item, naming the inner path.
- `drives.go` — the drive picker's data layer (the header comment has the rules). `listDrives`
  runs `lsblk -J -b` (column sets `lsblkColumnSets`: MOUNTPOINTS, then MOUNTPOINT, then `-p`
  without PATH) through `runDriveTool` (argv, timeout, `driveOutputLimit`; `TestMain` makes it
  "not installed"), and `parseLsblk` (pure) gives a `driveListing`: `driveInfo` volumes (a
  filesystem, its `disk`, mounts, `system`) and `diskInfo` disks (`mounted`, `system`), loop,
  zram, RAM disks, swap and containers left out; `driveIdentity` tells a device from another one
  under the same path. `checkDrive(op, dev, id, now, busy)` is the pure rule before a mount,
  unmount or power-off: a clean `/dev/` path, listed again and the same identity, not `system`
  (the home counts by path, resolved path and device), mount points verified (`checkMounts`:
  no U+FFFD, a mount root by statx), removable or USB and not `blocked` (a filesystem UUID shared with another device, or a
  mount point with no filesystem listed) for a power-off, and no active job on its
  mounts (`driveBusy` from `jobManager.activePaths`, by name or device, asked through `jobsOf`
  right before each program runs). `udisksArgv` is `udisksctl VERB
  --block-device=DEV --no-user-interaction`; polkit's refusal is a `*driveAuthError`
  (`errDriveNotAuthorized`, `driveRefusal`; its `recheck` is `checkDrive` on a new listing, before a session's terminal runs it). A mount point is taken from
  a new listing (`mountPointOf`), an unmount confirmed by one; `powerOff` unmounts the deepest
  first and stops at the first failure. Results: `drivesListedMsg` (`m.driveList`, numbered by `m.driveSeq`),
  `driveMountedMsg`, `driveUnmountedMsg`, `drivePoweredOffMsg`, which reload the panes on the
  mounts (`panesOnMounts`). The favorites' unmount (`unmountDriveCmd`) uses udisksctl for a
  filesystem lsblk lists and `umount` otherwise, or when polkit refuses. `driveMountedMsg.paneID`
  is the pane that asked (`mountDriveCmd(v, paneID)`), which goes to the mount point.
- `modal_drives.go` — the drive picker (`drives_left` Alt+F1, `drives_right` Alt+F2; the header
  comment has the rules): `drivesModal`, a `paneView` the size of the pane's box (`pickerBox`),
  opened by `m.openDrives(side)`, which first makes that side active (`activate`) since a dialog
  is drawn in the active pane's place, and reads the drives, `/proc/mounts` and the ssh hosts
  again (`rereadPicker`). `pickerSections` groups the listing by disk (then the mounted drives
  without lsblk, then `m.sshHosts`); `pickerEntries` are what the cursor moves over, kept by
  `pickEntry.key` across listings. Enter goes (`goTo`) or mounts (`mountDriveCmd` with the
  pane's id; `driveMountedMsg.apply` calls `m.mountedGo`, which moves the pane and closes its picker
  only while that picker is open, else says "Mounted at …"); `u`
  unmounts with no question; `p` asks through an armed `confirmModal`. `checkDrive` on the
  listing shown gives the refusals as the picker's `note`. `m.driveDoing` (device → "mounting…")
  is what the picker started, cleared by the results (`driveFinished`); `m.driveDone` /
  `m.driveErr` say a listing is under way or failed. `offerDriveTerminal` turns polkit's
  refusal (`driveRefusal`) into a question to run udisksctl through `runInTerminal`, over the
  picker when it is on top, else `openBelow`; it runs with `runOptions.relist`, and
  `programExitedMsg.relist` reads the drives again. Enter on a host calls `m.connectHost(paneID, host)`, which
  connects the pane through `m.dialSFTP` (`modal_connect.go`; target `hostTarget(h)`, the remote home). `driveGlyphs` has the Unicode and ASCII marks.
- `modal_connect.go` — the Connect dialog (`sftp_connect`, Alt+S; the header comment has the
  rules): `connectModal`, a `paneView` in the active pane's place (`pickerBox`), opened by
  `m.openConnect`, which rereads the ssh hosts. A `textinput` read live by `parseSSHTarget` (the
  line under it: `note`, "Connecting to …", else what `connects` gives: the target's label and the folder, or why not), then `connectChoices(query)`: the
  recent targets, then `m.sshHosts`, each narrowed by `sahilm/fuzzy` (`fuzzyChoices`); `cursor`
  -1 is the field. Enter (`connect`) and Ctrl+T (`connectInTerminal`); Tab (`complete`); Delete
  forgets a recent target. `m.dialSFTP(paneID, t, dir)` is the one connect path of the dialog and
  the drive picker: `m.startSFTP` (`connectSFTP` saying whether it makes a new connection), and
  only then its result wrapped in a `connectReplyMsg` numbered by `m.dialSeq`, which closes the
  dialog whose `dial` it is once connected or for the login offer, and makes any other failure
  its `note` (also logged with `logNotice`, no toast; `sftpConnectedMsg.release` lets go of the
  connection, as `apply` does); a reply for another dial applies as without the dialog.
  A paste of several lines, and text that would not draw as itself (`drawsAsItself`), is
  refused, as the field draws its value raw. Recent targets: `m.remotes` (`[]savedRemote`: host,
  user, port, absolute path, never a password), at most `recentRemotesMax`, newest first;
  `validRemotes` checks them on load, `withRemote` / `withoutRemote` change them. `m.remoteSaves`
  is the session's changes (`mine`, `forgotten`); `rememberRemote` (from `sftpConnectedMsg.apply`)
  and `forgetRemote` save through `saveRemotes`: `mergeState` replaying them (`onto`) on the
  file's list, numbered by `nextSave` with their own record `remoteWrites` (an older one is left
  out, so a forget wins; updateState's numbering is not touched, so favorites saves are never
  dropped for it); `remotesSavedMsg` takes the file's list back from the last save asked for
  only, and `saveOnExit` calls `remotesUnsaved`. `targetText` writes a target as the field reads it.
- `mount.go` — `mountOf` returns a `mountKey`: the mount ID from `STATX_MNT_ID` (Linux 5.8),
  else `st_dev`, which cannot tell a bind mount of the same filesystem. Tests replace the
  `mountOf` variable to make a directory look like a mount point.
- `actions.go` — the actions registry. Every command is an `action`: a `name` (for config
  keymaps), a key-bar and palette `title`, a `help` line (help screen, palette,
  documentation), a `group` (a heading of the help screen, see `helpGroups`), default `keys`
  (the first is the main one; F-key aliases are just more keys), an `enabled` condition with
  its `needs` text (what the palette says when it cannot run; set together, a test enforces
  it) and a `run` function. `keyLabel` / `keysLabel` spell keys for the help screen and the
  palette ("Alt+C F5"). `defaultActions()` lists them in documentation and palette order, and
  the key bar keeps the first ones when the terminal is narrow, so Quit, Help and Palette come
  first; the model
  holds them in `m.actions` with `m.keymap` (key → action), both set by `setActions`.
  `runKey` runs a key's action through `action.do`, which skips a disabled one, so call `do`
  rather than `run`; the key of a disabled action does nothing and never reaches the pane.
  `do` ends the quick search and any Shift range first (`pane.endTyping`). A key that types
  (`typesText`) runs its action in `runKey` only while the quick search is empty, and types
  otherwise. The key bar, the help screen, the palette and the shortcut table in DOCUMENTATION.md are
  generated from the actions. A new command is one line in `defaultActions()` with a run
  method (or `opens(someModal{})` for a dialog), never a key string matched in `Update`;
  then regenerate the documentation (see Commands). These actions have no default key:
  `swap_panes` (`m.swapPanes`, tabs.go: the sides trade `leftPane`/`rightPane` and `tabs`, the
  keyboard stays with its pane, `relayout`), `parent` (`m.goParent`, pane.go: up as Enter on
  `..`, or `leaveCmd` at a `nestedSource`'s top) and `quick_search` (`m.startSearch`: sets
  `pane.searching`, so `pane.typing()` holds with an empty query and runKey lets typing keys
  type; `stopSearch` ends it, as `endTyping` does), and the navigation actions the vim preset
  binds (`cursor_down`, `cursor_up`, `cursor_top`, `cursor_bottom`, `half_page_down`,
  `half_page_up` through `cursorAction`, `open` through `m.openEntry`; keymaps.go), which move
  with the pane's own `cursorBy` and `openCursor` (pane.go, what the arrows and Enter call)
  inside `m.movePane` (selectionLost, followCursor). `keyLabel` writes a character alone as
  typed (`g`, `G`). `m.keyRuns(key, name)` lets a modal close
  on the key that opened it (never a typing key, which a dialog types), and `m.keyOf(name)` names an action's key in a message.
- `keymaps.go` — key presets (the header comment has the rules): `[keymap] preset`
  (`keymapConfig`, `name()`, `keys()`, whose error names `presetNames`) picks an entry of
  `presetKeys` (action → keys, written as `[keys]` is): `twin` (none: the defaults), `mc`,
  `tc`, `vim` (letters for the navigation actions and for actions that ask or undo: d is
  `trash_ask` (`m.trashAsking`, actions.go: Trash through an armed `confirmModal` always, so
  `dd` asks once), r, v, o, q). While the side panel has the keyboard, the viewer's letters
  h, d, r, w that do not apply do nothing (`panelKeyPress`), never the preset's action. `[keymap] type_to_search` (`TypeToSearch *bool`, `typeToSearch()`: nil is true, false
  for vim) off makes `m.typedOff` drop, in `updateInput`, a typed key or paste no action took
  while the pane is not `typing()`, so only `quick_search` starts a search; the help's Type
  line says so (`typingOffHelp`). `config.actions()` runs `applyKeys` twice, the preset
  over `defaultActions()` and then `[keys]` over that, so the user's keys win; `TestPresetsApply`
  checks every preset (no error, no `paneKeys`, quit keeps a key). The shortcut table has a
  column per preset other than twin (`shortcutTable` in docs_test.go).
- `select.go` — selecting many entries, all on the entries the pane shows and never `..`:
  `groupMatcher` (the pattern of `+` and `-`: the filter's syntax, a trailing `/` means folders),
  `pane.mark` (select or deselect what a predicate takes), `invertFiles`, `selectByExtension`,
  `selectSameAsOther`, and `rangeStep` for Shift+Up/Down with `pane.ranging` (a `rangeMode`:
  the first press decides select or deselect; any other key ends it). `endTyping` ends the
  quick search and the range; `keepSearch` clears the search after a reload when the entry it
  found is no longer under the cursor.
- `compare.go` — Shift+F2. `compareListings` is pure: from the two listings it returns what to select on each side (`picks`) and `hourApart` (every newer file exactly 1 h apart with equal size, for the DST hint); times within 2 s are equal, folders compare by name only. `compareDirs` is the action and holds the refusals (a pane still loading, an incomplete listing, both panes on one directory), which leave the selections as they were. `pane.complete` comes from `directoryLoadedMsg.complete`, set only from `listDir`'s own error.
- `sync.go` — Synchronize Directories (`sync_dirs`, palette only; the header comment has the
  rules). `scanTrees` (a `jobScan`, cancellable, read-only) walks both trees together by
  descriptor, never following a link or entering another mount, and pairs entries by name byte for
  byte; `syncLookAt` asks a side for a name it did not list, so a case alias (a case-insensitive
  side) blocks every entry it touches. `classifySync` is pure (`syncState`: same, one side newer,
  differs, one side only, blocked; times within `compareTolerance` are equal) and
  `defaultSyncAction` gives the default plan. The run is one `jobSync` (`syncRun.work`): copies
  through `transferBatchAt` into a destination reopened from its top with `dirOpener.reopen`,
  every source and overwritten file checked against the scan (identity, change time, size, mtime;
  one-sided folders also counts and newest time), then trashes through `trashFilesIn` relative to
  verified folders. Never deletes for good. A `syncScan` is shared between model copies: never
  change it.
- `modal_sync.go` — `syncModal`, the plan: a `wideModal` (both panes' place, see `modal.go` and
  `panesView` in `view.go`) opened with `openBelow` and a `keyGuard`, as it arrives from the scan's
  result. The user's choices are a map by entry index, a new map on every change; `hidden` groups
  (`groupSame`, `groupDifferent`, `groupOneSide`) decide what is shown and so what runs. `syncGlyphs`
  has the Unicode and ASCII marks; `overwritesNewer` marks a copy over a file that is not older.
- `sort.go` — `sortSpec` and `sortFiles`, which sorts by keys computed once per entry
  (`naturalKey` makes the natural order a plain string comparison; `keyHead` compares the first 16
  bytes as numbers; from `sortPartMin` entries `inParts` / `sortInParts` work in parts side by side,
  merged to the order one sort gives; `sortFilesAfter` leaves room for `..`); `newFilterMatcher` (substring
  or glob, case-insensitive); `panesConfig` (`[panes]`, applied by `applyPanes` at start and on a
  change of the config, which touches a pane only for a setting that changed); `hideCause` and
  `pane.hider` say why an entry is not shown (filter or hidden file), for `leftOut`,
  `hiddenFocus` and the footer. `pane.sortBy` is a command: it numbers the request (`sortSeq`)
  and the `sortedMsg` is dropped if stale, so a large listing sorts off the UI thread while the
  header changes at once. `modal_filter.go` is the filter line; the filter itself lives on the
  pane and outlives the modal.
- `config.go` — `config.toml` (sections `[keys]`, `[keymap]`, `[[plugin]]`, `[theme]`, `[panes]`, `[preview]`, `[shell]`, `[archives]`, `[ssh]` and `[gui]`) at `$XDG_CONFIG_HOME/twin/` (`configPath`): `readConfig` decodes
  it with BurntSushi/toml, and an unknown setting is an error. The `Open` field holds the `[[open]]` rules, checked in `loadConfig` by `checkOpenRules`; the `Menu` field holds the `[[menu]]` entries of the user menu, checked by `checkMenu` (`menu.go`); the `Plugins` field holds the `[[plugin]]` entries, checked by `checkPlugins` (`plugin.go`), whose actions `pluginActions` appends to `defaultActions()` before the keys. `config.actions()` applies the
  `[keymap]` preset (keymaps.go) and then its `[keys]` to `defaultActions()`, both through
  `applyKeys` (`renamedActions`, a `renamedAction{to, why}` per old name, maps an old `[keys]` name to its new action through `withRenamedActions` with a notice, or explains one with no replacement, `delete`; `renamedSettings` / `readRenamed` do the same for config settings, read from the same bytes, so a v1.x rename keeps old configs working): a named action gets exactly the listed keys, and other actions
  lose those keys; quit must keep one. `normalizeKey` spells a key as Bubble Tea does and rejects one no key press
  could match: names come from `keyNames`, built from Bubble Tea's own, and a keypad name
  alone or with Shift (`plus`) becomes its character (`keypadChars`). Keys in `paneKeys`
  (a test checks it against `pane.update`; it includes shift+up/down) stay with the pane; keys
  that type (`typesText`) may run an action. `layoutKey` in `update.go` runs `keypadKey`, which
  gives a keypad key that arrived without text its character. Any mistake returns an error and no actions,
  so the keys never end up half changed; `inFile` names the file on every line. `watchConfigCmd` polls the
  file's `fileStamp` every `configPollInterval` and rereads it on a change; `configMsg.apply`
  takes the result and schedules the next check. `loadConfig` returns the config with its
  actions; `m.setConfig` stores both as `m.cfg` and `m.actions` (`configMsg.changed` tells a
  reread from an unchanged file). `previewConfig` is `[preview]` (`syntax`, `markdown`, `programs`, `images`):
  `options()` makes the `previewOptions`, `check()` refuses an unknown `images`. `archivesConfig`
  is `[archives]` (`enter`, `enterOn()`: nil is true; a bool has nothing to check). `[gui]` is `guiConfig` (`terminal_emulator.go`; its font settings, `font`, `font_size` and `fallback_fonts`, are read as `any` so that a wrong type is said in Twin's words, and parsed by `checkFont` of `window_look.go`). A new setting is a field of `config`, added
  with the feature it sets.
- `state.go` — `state.json` at `$XDG_STATE_HOME/twin/` (`statePath`): the favorites (nil means
  never saved, so the defaults), the right pane's directory and the recent SFTP targets
  (`Remotes`, see `modal_connect.go`; `initialModel` loads them through `validRemotes`). Every save goes through
  `updateState`, which reads the file, changes only this session's part and writes it back
  through a temporary file. So two Twins keep each other's changes, and an unreadable file is
  never written over. Saves are numbered (`nextSave`) and an older one is dropped, since
  commands finish in any order. `m.setFavorites` saves the favorites (not after an unreadable
  start, `stateUnread`, when they are the defaults); `Main` calls `saveOnExit` for the right
  pane's directory, including on SIGHUP, and the favorites only if their last save
  (`favoritesSave`) was never written. `startDir` falls back to the working directory when the saved one is
  gone. `mergeState` is `updateState` for a change that only adds to the file or takes out of
  it (visits, forgetting), so saves in any order lose none. Both take `lockState`, an `flock` on
  `state.json.lock` beside the file, around read → write, so two Twins never lose each other's
  save; the lock file stays in place, empty. `lockFile(path, wait)` is the same flock with a bounded wait, which the command line's history uses.
- `history.go` — directory history and frecency. `dirHistory` is a pane's back/forward list (100
  entries, local directories only, each with the cursor's entry); `directoryLoadedMsg.apply`
  calls `recordVisit`, the one place every way of moving is recorded, and Back/Forward/the history
  list move along it without pushing (`historyCmd`, which drops a gone directory with a notice).
  `frecencyState` on the model holds the visits not saved yet (`pending`) and the `forgotten`
  directories; `addVisits` and `frecencyScore` (zoxide-like aging) rank them, `pruneFrecency` caps
  the map, `recentDirs` gives the favorites' Recent. Visits are saved by `scheduleFrecencySave`
  a few seconds after the first one, through `mergeState`; `m.forget` removes a directory and
  keeps it out of every later merge until visited again. `[history] zoxide` (`historyConfig`)
  makes `importZoxide` read `zoxide query -ls` through the stubbable `runZoxide` (2 s timeout);
  those directories are only seeds for the ranking, never saved.
- `view_jobs.go` — the job strip between the panes and the status bar: `jobGlyphs` (the Unicode set and
  the ASCII one for `env.asciiOnly`, which also holds the text parts like arrows), one line per job
  or one summary line (`maxStripJobs`, `minPaneWithStrip`), progress bars, rate and ETA formatting.
  `m.syncJobs()` takes the snapshot (`jobList`, `jobsAt`) that the strip and the panel draw, keeps
  the flash bookkeeping (`jobFlashes`; a job that just ended stays for `jobFlashDuration`, twice
  as long when failed, until `jobFlashOverMsg`; tests set it to 0) and lays the panes out again
  when `barHeights` differ from `laidBars`.
- `view.go` — `View()` (a `tea.View`: alt screen, keyboard enhancements and the mouse mode, cell motion while `[view] mouse` is on, are declared there; `keyBarHints` lists the key bar's keys, drawn by `keyBarView` and hit by clicks)
  and the layout: the two panes (each from `pane.view()`; `panesView` draws the panel in place of the inactive one), status bar and key bar
  (`keyBarView`: one line, each bound F-key with its action's title, dimmed while the action is
  disabled, the width shared out). A terminal too short for the panes
  and the bars drops the key bar, then the job strip, then the status bar (`bars()` decides; `barHeights` lists the heights), and `render` cuts
  the screen to the terminal's size. `newLayout` shares a terminal out into a `layout`: the bars (`barHeights`)
  take their lines and the panes the rest, every size clamped at 0 and the right pane taking
  the odd cell (`w - w/2`). `m.resize` runs on `tea.WindowSizeMsg`; `m.relayout` redoes the
  sizes whenever a bar's height may change (a new config) and keeps each cursor in view. A
  modal's pane view is
  cut to the pane's box, so it never shifts the other pane. Lip Gloss v2 counts borders and
  padding in `Width`/`Height`: `pane.width`/`height` are the content size inside the border,
  `pane.boxSize()` the size on screen, `pane.listRows()` the entries it shows, the whole content height (PgUp/PgDn move
  by that).
- `watch.go` — auto-refresh of the panes. One shared `dirWatcher` (`fsWatcher` on fsnotify;
  tests use fakes) watches each shown local directory once, not recursively. After each
  installed listing `retargetWatch` sets the watched directories through a numbered command
  (`watchSetMsg`; an older number is ignored, since commands finish in any order). Events reach
  `Update` through `watchNextCmd`, a Cmd loop that blocks on the watcher's channel after a 50 ms
  collection window, so a storm is one `watchEventsMsg`. Each pane has a `watchBurst`: a reload
  runs `watchQuiet` (200 ms) after the last event and at most every `watchEvery` (1 s) during a
  burst, timed by `m.watchTick` (`tea.Tick`, replaced in tests), and goes through `refreshCmd`;
  `pane.pending` stops a reload being asked while one is in flight. During a burst the git
  status is read at most every `watchGitEvery` (5 s): the other reloads set `keepGit`, which
  keeps the cached status. Failures (no inotify, the watch limit) are reported once.
  `[view] watch` (`viewConfig.watchOn`, default true) starts and stops it live. `newModel` has
  no watcher, so tests never start one. Ctrl+R (`reread`) is the manual path.
- `theme.go` — a `palette` of semantic colours (`tokens()` names them for `[theme.colors]`), the
  built-in `themes` in a dark and a light mode, and `themeConfig` (`[theme]`: `name`, `mode`,
  `colors`, parsed by `check`; `eza`, see `eza_theme.go`). `themeConfig.pick` chooses the palette for the terminal's colour
  profile and background: 16 colours gives the ansi theme, none (or `mono`) no colour, and both
  leave out the config's colours. `m.restyle()` rebuilds `m.styles` from it (and bumps `m.styleGen`, which keys the preview cache), and
  `terminalEnv` (`m.env`: `nerdFont`, `lsColors`) is the terminal's environment, read by
  `readTerminalEnv` only in `initialModel`; `newModel` leaves it empty so tests never depend on
  the terminal running them. `setTerminalColors` takes `tea.ColorProfileMsg` and `tea.BackgroundColorMsg` (`update.go`
  routes them; `Init` requests the background). `m.colorsDropped` keeps `logNotice` (a log line
  without a toast) to one note per config read. The unknown-colour error says the colours are
  listed in DOCUMENTATION.md, so a new token goes in that table. In a session (twin-gui) light or
  dark is the host's word (`SessionOptions.Light`, `Session.SetLight`: `m.lightBG`, with `m.termBg`
  forgotten), `[theme] mode` deciding over it as over a terminal's background, and the palette's
  `Fg` and `Bg` are the window's own colours (`window_look.go`).
- `styles.go` — `newStyles(palette, plain)` builds the `styles` struct; there are no style
  globals, views take `m.styles` (`pane.view(st *styles)`). Sizes (borders, padding) are the
  same in every theme (`layoutStyles`); `plainStyles` is the colourless set. The key bar, help and palette use `hintKey`, `hintLabel`,
  `disabled`, `panel`, `heading`, `secondary`, `note` and `infoToast`; `st.folderBranch` is the branch after a folder's name; `inactiveCursor()` is the
  cursor row of a command the palette cannot run. `st.entry` styles a
  row; the cursor row has a style per entry kind, in the active and the inactive pane, chosen
  by `contrast` (WCAG luminance) against the cursor's background. With `[theme] ls_colors`,
  `restyle` sets `styles.ls` from `m.env.lsColors` (nil for mono) and `entry` returns the
  LS_COLORS style, except for a selected entry; on the cursor `lsOnCursor` keeps its colour at
  `minCursorContrast` and its bold only. `TestGoldenThemes` holds an
  ANSI golden per theme. `styles.syntax` and `styles.markdown` colour the previews, `styles.plain`
  says there is no colour, and `styles.imageBg` is what a picture's transparent parts lie over.
  `styles.bidi` is how a view marks right-to-left text for a window (`bidi.go`), off outside a
  session.
- `trash.go` — the freedesktop trash (F8 and Delete reach it through `trashTargets` and `trashJob`, Alt+D through `trash_ask`, which always asks, since Esc then d arrives as Alt+D; Delete stays with the quick search while it has text, `searchKeys`; a batch over `trashAskAbove` asks first):
  `trashFiles(ctx, src, files, prog)` moves items into the home trash or a filesystem's
  private `.Trash-$uid` (a shared `.Trash/$uid` only when `.Trash` is root-owned and sticky),
  always by rename, never a copy (`errNoTrashHere` means: offer to delete for good). A `*noTrashError` (`trash`, `reason`: `noTrashCrossDevice`, `noTrashNoDir` or `noTrashChecks`) is that error for an item whose filesystem genuinely has no usable trash; permissions, a full disk, quota and I/O errors are ordinary errors and never become one. `trashFilesIn(ctx, dir, files, prog)` is `trashFiles` for entries of an open `dirHandle`: `trashFileAt` renames each relative to its descriptor, only while the folder its path leads to is that folder. `trashPlaces(dir)` lists the trash directories a trash of `dir` may touch; `notInside` checks a path against them.
  Everything below the top is opened with `O_NOFOLLOW` and checked on its fd; the
  `.trashinfo` is written, fsynced and its directory fsynced before the rename. `untrash`
  restores relative to the original folder's fd with RENAME_NOREPLACE, never outside the
  filesystem's top; `listTrash` and `trashDirs` (which returns the mount list's error with
  the directories, each filesystem's trash once) serve the trash browser.
- `git.go` — git status for the panes (shown through `pane_git.go`, `pane_header.go` and the git column of `pane_view.go`):
  `newGitCache()` (owned by the model) runs `git status --porcelain=v2 -z` once per repo root
  inside a command (`get`; `invalidate` is safe in `Update`), and `parseGitStatus` /
  `marks` / `dirMark` turn it into per-entry marks. Browsed repositories are untrusted: read
  the "Trust" comment before changing how git is run — repo-scope filters are pinned, no
  fsmonitor, no transport, git stops at the root, odd `.git` layouts get no status. Every run drops `GIT_CONFIG` and the pathspec variables from the environment and pins `core.hooksPath` and `diff.orderFile`; `gitCommand` finds git by `absoluteLookPath` and gives it `absoluteEnv(gitEnv(...))`, so neither git nor a program the user's config starts through a shell in the repository (a git-lfs filter) is found by a relative PATH entry. The diff for the previews: `gitDiff(ctx, gitDiffSpec)` runs the plumbing (`diff-files`, `diff-index`), never `git diff`, which writes nothing; `gitDiffSpec.check` keeps its paths inside the repository and `diffSizes` sizes every blob first (`gitDiffMaxFile`, `errTooBigToDiff`); output stops at `gitDiffLimit`. Folder branches (`folder_head.go`) run no git at all; the Trust comment points to it.
- `utils.go` — small pure helpers (`sgrOnly` keeps only SGR sequences of a renderer's output, `stripControls` readies a file's text for a renderer; `unsafeRune` also names U+10EEEE, Kitty's placeholder, and the prepended concatenation marks; `fuzzyMatch` for quick search, `calculateWrappedLines` for
  preview text wrapping, `truncateStart` for a long path, `clampIndex`, `oneLinePaste`, `safeText`, `safePreview`, `truncateMiddle`).
- `session.go` — the model run without `tea.Program`, for a host that is not a terminal (the GUI;
  the comment at the top has the runtime's rules and the one on `Session` the host's contract).
  `NewSession(SessionOptions)` is `loadModel` plus `initCmd` with the host's seams: `Clipboard`,
  `CellSize`, `Graphics` (what Twin sends as `tea.RawMsg`, and the goodbye: whole commands, which
  `DecodeGraphics` of `preview_kitty_decode.go` reads; the slice is the host's to keep), `Wake` (the
  frame may have changed), and the terminal environment from the options (`NerdFont`, `LSColors`,
  `Kitty`, and `PicturePixels`, `PictureSide` and `PictureUncompressed`: what a picture is sent
  as, for a window that draws it at its own pixels; `sessionEnv(opts)` makes the `terminalEnv`,
  with `PicturePixels` cut to `PicturePixelsMax`, 2^24), never the process's. `CellSize` is asked when a `tea.WindowSizeMsg` is handled
  (`cellSizeCmd`), so a host whose cell changed sends the size again, changed or not, and the
  pictures shown are made again (`TestSessionPictureReachesHost`). One loop goroutine runs `Update`; each command runs on its own; a batch
  and a sequence are run as Bubble Tea runs them and `tea.QuitMsg` ends the loop; any other
  message of the bubbletea package is reported in the error log, never dropped silently. `Send`
  takes only the host's input (key, paste, mouse, window size, background colour, colour
  profile). `Frame()` is the last `m.render()` with a `Seq` that grows when it changes, rendered
  when the queue is empty or every 16 ms. `RequestQuit` is the window's close button: the quit
  action, and with jobs running an armed `quitQuestionModal` on top (the quit key opens the same
  type unarmed, so they never stack). `DragPaths(col, row)` asks what a drag from the cell last
  pressed takes (`drag.go`): queued as a `dragAskMsg` behind every message sent before, checked in
  a command, waited for at most `dragWait` (1 s) and given up at once when the session ends
  (`ErrSessionEnded`); never called from `Wake` or `Graphics`. `Painted(seq)` is how the host says a
  frame is on the screen, without which no drag is allowed (`drag_screen.go`). `Notify(text)` shows the host's text
  (a refusal, a drag's note) through `m.notify`. `DragTried()` is the host saying that the press
  became a drag attempt (`dragTriedMsg`, sent before `DragPaths` is asked): it marks the click
  (`clickMemo.tried`), so the click after it is never the second of a double click on it,
  whatever becomes of the drag, and the press stays the one `DragPaths` answers for.
  `DragStarted()` is the host saying its drag of the
  last answer has begun (`dragStartedMsg`): the click is forgotten, as after a key press, so the
  next click is no double click of the press dragged (whose release the window never sees) and
  nothing is dragged from that press again; nothing else changes. `Close(timeout)` cancels the jobs first, waits for the loop
  (at least `minLoopWait`), then runs what `twin-fm` runs after its program: `endRun` (stop
  watching, `jobs.stop`, `sftp.closeAll`) and `afterRun` (graphics goodbye, `saveOnExit`), both in
  `main.go` and shared with `runTwin` / `Main`; it also stops finds and size counts. A loop that
  does not end is `errLoopStuck`: nothing is saved and, as after a job that did not stop
  (`errJobLeft`), no other session starts in the process (`errSessionStuck`). A result that
  arrives after the end and owns something has a `drop()` (`watchStartedMsg`, `dirSizeMsg`).
  The seams go through `activeHost`, one `sessionHost` a process (`ErrSessionOpen`); `twin-fm`
  never sets it, so each seam falls through to what it did: `copyToClipboardCmd`, `cellSize()`,
  `programInTerminal` (what `runWith` and the ssh login call in place of `execProcess`) and
  `pluginInTerminal` (in place of `execPlugin`). With `SessionOptions.Terminal` both run the
  program in the user's terminal emulator (`terminal_host.go`; `NewSession` refuses the option in a
  program that did not call `ChildMain(TerminalRole)`); without it the program is refused (`errNeedsTerminal`). The callback that releases what
  the command held runs either way; once a session ran in the process (`sessionsRan`) a late one
  never reaches `tea.Exec`. In a session `setActions` disables `shell_split` and `edit_split`
  (`windowActions`, actions.go). `logNoticeMsg` puts a line of the host side's in the log.
  `Frame.Look` is how the window is to look under the frame (`window_look.go`): `publish` makes a
  new frame when the text, the size or the look changed, and keeps the look's pointer while it is
  the same; the frame before the first size has it too. `SessionOptions.Light` is the desktop's
  colour scheme at the start and `Session.SetLight` a change of it. A session's frame also
  carries the marks of right-to-left text (`bidi.go`) while its look has `Bidi`.
  `TestTeaCallsAllowlisted` fails on a bubbletea function used outside its allowlist and on a
  direct `execProcess(` / `execPlugin(` call, so a new `tea.` helper cannot go dead in the GUI
  unnoticed. `ChildMain(roles...)` is the re-exec roles a program's `main` calls first: the Markdown
  child always, the trampoline only with `TerminalRole`, which `twin-fm` does not name; `KeyNames` and `BoundKeys` are for the host's key translation test.
- `window_look.go` — how a session's window is to look (the header comment has the rules): `Look`
  (`Light`; `FG` and `BG`, the theme's text and background as `LookColor`s, which keep a basic or
  indexed colour's number; `Font`, `FontSize` in points and `FallbackFonts`, the `[gui]` settings)
  and `m.look()`, which picks the palette again (`themeConfig.pick`; the mono theme and a theme
  with no colour get `monoDark` / `monoLight`). `lightMsg` is `SetLight` on the loop: `m.lightBG`,
  `m.termBg = nil` (a session's pictures lie over the theme's background), `restyle`; nothing at
  all when neither changes, since a restyle is a new `styleGen`, which keys the preview cache.
  `guiConfig.checkFont` reads `[gui] font` (`fontFamily`: a name in quotes, trimmed, at most
  `fontNameMax` bytes, `pluginText`), `font_size` (`fontSize`: a number from `fontSizeMin` 6 to
  `fontSizeMax` 72, whole or not; NaN and Inf refused) and `fallback_fonts` (a list of families,
  at most `fallbackFontsMax` 16) into `guiConfig.font`, `fontSize` and `fallback`. Twin knows
  nothing of the fonts installed: the host says when a family is not there. twin-fm checks the
  settings and uses none (`TestGUIFontLeavesTheFrame`). `Look.Bidi` asks the host to put
  right-to-left text into visual order (`[gui] bidi`, on unless the config says false): with it
  the frame carries the marks of `bidi.go`, and a change of it is a new look and a new frame.

Outside `internal/twin`:

- `internal/cellgrid` — for the GUI: `Parse(frame, w, h)` / `ParseInto` turn a rendered frame
  (`m.render()`'s text with SGR sequences) into a `*Grid` of `Cell`s the window draws one by one
  (the package comment has the rules). One cell per column; a wide cluster is a head cell of
  `Width` 2 and a continuation cell; clusters and widths are `ansi.StringWidth`'s, line by line,
  as lipgloss laid the frame out, so a column never shifts. Only SGR changes anything: whatever
  else a frame holds is left out and counted in `Grid.Skipped` (0 for a frame that is all drawn);
  `Truncated` says the byte limit came before the last row. `Color` keeps Default, Indexed and
  RGB apart, Reverse stays an attribute (`Style.Resolve`), a Kitty placeholder is one cell with
  `Placeholder` set, and `Cell.Placement()` reads it: the image's id (the 24 bits of an RGB
  foreground, never 0) and the row and column of the image's grid, through `diacritics`, which is
  `kitty.Diacritic` the other way round. It reads only what Twin writes on true colour (two
  diacritics, an RGB foreground): any other placeholder names no picture, a cell made by hand
  with `Placeholder` set and another text included. `Runs(y)` gives a row as runs of one style; `Plain()` and `ANSI()` serve the
  tests. It imports nothing of `internal/twin`. The `frame` helper of `golden_test.go` parses
  every frame it cuts and panics unless the grid reads as the golden text, leaves nothing out and
  gives each cluster its `ansi.StringWidth` columns: every golden test is a test of the grid too.
  `TestParseGoldenANSI` does the same from the colour goldens' files and checks styles against
  lipgloss's canvas; `FuzzParse` holds the invariants.
  Right-to-left text (`bidi.go`; the header comment has the rules): `ParseInto` also reads SDS
  (ESC [ 1 ], ESC [ 2 ], ESC [ 0 ] or ESC [ ]) as the fields of a row, `Grid.Fields(y)`, which
  take no cell and are not counted in `Skipped` (a field open at the row's end ends there, a start
  inside one ends it, an end with no start says nothing; any other parameter is no mark, and is
  counted, and so is the same after the 8-bit CSI byte 0x9B: a mark is `ESC [` … `]` only,
  `TestMarkOnlyAfterESC`), and notes the rows that may hold right-to-left text (`rtlRows`, a bit a row, no memory
  of its own) on the path of a cluster that is not ASCII. `Grid.ToVisual(*Bidi)` then moves the
  cells of each field into visual order at the field's direction, and those of unmarked text by a
  rule that keeps to a word or a phrase (left-to-right base; a run ends at box drawing, two blanks,
  `/`, `|`, an arrow, a placeholder and a field: `separates`, which goes by a cell's first
  character, as `blankCell` does, so one that a mark of the next text joined is still one); once a parsed frame, in the `Bidi`'s
  memory, with no allocation; a row with no right-to-left text is not looked at. Cells move only
  within their field or run, a wide cluster as one, each with its style; a field with a
  placeholder is left alone. `Bidi.Moved` tells a test where each cell went. The ordering is
  UAX #9 for one run at one level (`resolve`: W1–W7, `brackets` N0, N1–N2, I1–I2, L1, L2, L4), a
  cell's class its first character's; explicit embeddings, overrides and isolates are not followed
  (boundary neutrals and neutrals). The tables are checked in, so that the root module needs no
  `golang.org/x/text`: `bidi_classes.go` (`bidiRanges`, `bidiUnicode`; generated from x/text by
  `TestBidiTables` of `gui/internal/host` with `TWIN_BIDI_TABLES=write`, which also holds it and
  the brackets to x/text on every run) and `bidi_mirror.go` (`mirrors`: mirrored characters and
  bracket pairs, made once by `testdata/bidi/make.py mirror` from GNU FriBidi). `TestBidiCases`
  holds `resolve` to `testdata/bidi/cases.txt`, some 2,000 texts with FriBidi's levels and order
  at both directions (`make.py cases`). FriBidi 1.0.18 is no oracle for a combining mark after a
  bracket (it pairs the brackets otherwise than BD16 and N0): `make.py` leaves those texts out,
  and `TestBidiMarkAfterBracket` and `TestBidiCanonicalBrackets` (U+2329/U+232A pair with
  U+3008/U+3009) hold them by hand. `TestBidiAgainstXText` of `gui/internal/host` compares
  `ToVisual`'s order with x/text's public `bidi.Paragraph` over 8,000 generated texts read from
  the right and those read from the left that its API can tell (it gives only whether a level is
  odd, so no digits there; and it never pairs brackets, so none in the alphabets).
  `FuzzToVisual` holds the invariants.

### Key conventions

- File operations (copy/move) always operate from the *active* pane to the *inactive* pane's
  current path. Targets come from `pane.targets()`: the selection, or the file under the
  cursor when nothing is selected. Selections are cleared on copy/move/delete.
- Writes in a batch create free destinations with `RENAME_NOREPLACE`, re-check an approved
  overwrite target by identity right before replacing it, and never remove what the batch did not
  create itself.
- The synthetic `..` entry has `IsParent` set and is never a target: it can't be selected,
  deleted, copied or moved. Use `IsParent`, not `Name == ".."`.
- Never walk a tree by joined paths. Open folders with `dirHandle` / `openChild` and look at,
  create, rename and remove entries with the `*at` calls relative to those verified folders;
  paths are for messages and records only.
- Copy/move is plan → resolve → execute. `planTransferInto` runs `planBatch`, which sorts the
  batch into clean files, conflicts and rejected files (`..`, source == destination, a
  directory into itself) without touching anything. `Update` then opens the conflict dialog
  (`modal_conflict.go`) and only when every conflict is decided runs
  a transfer job once for the clean files plus the ones chosen for overwriting. Esc
  cancels the whole batch. `transferFiles` re-checks the same safety rules.
- No tree walk (delete, copy, move) crosses a mount point: it skips or refuses the
  entry with `NAME is a mount point; ...` and goes on.
- Copy, move and delete are jobs: start them with `m.startJob`, never by running the engine in
  a command of your own. A test of more than one job runs them with `drive` (`jobs_test.go`),
  which runs the commands to the end, not `send`. A test that presses keys while jobs run (pause,
  cancel) uses `jobRunner` (`jobs_ui_test.go`; `drive` is built on it).
- Text from the filesystem, errors or files is drawn only through `safeText` / `safePreview`
  (`utils.go`) at the drawing boundary, never changed in the model or in the paths operations
  use. `TestHostileNamesRenderInert` must cover any new draw site.
- In a window, text of a file that is to be read as one is marked through `styles.bidi`
  (`bidi.go`), after `safeText` and after it is cut to its cells, and never across two things a
  click tells apart; twin-fm's frame must stay the same bytes (`TestBidiLeavesTwinFM`). A row
  with marks that goes into a Lip Gloss box may be wrapped by it: draw it through `panesView`
  (or run `styles.bidi.whole` on the box), so that a row whose marks are not whole loses them.
- A target set that was a selection never silently becomes the cursor entry. When a reload
  leaves no selected file as it was, `pane.selectionLost` is set and `checkSelection` makes
  copy, move and delete refuse; only moving the cursor to another entry, Insert or showing
  another directory clears it (Esc and keys that move nothing do not). `applyListing` also
  returns `replaced` when the directory itself is a different one (its `fileID` changed): the
  cursor goes to the top, the selection is dropped and the change is logged.
  `deletePrompt` words the delete question (folder, count of folders, a symlink is a link).
- Copy and move open a source with `O_NOFOLLOW` and check it against the stat that chose the
  branch (file, directory, link), so a source swapped in between is refused, not read through.
- Errors go through `m.reportError(err)`, which appends to the error log (Alt+L) and shows
  a status-bar toast; return the command it gives back so the toast expires. Never drop an
  error or store it without reporting it.
- Operations re-check each target's identity right before acting (`unchanged`, in the command's
  closure, not at the key press), refusing a file that was replaced since it was listed. A new
  operation on files does the same.
- Results say which pane, source and directory they belong to, never "the active pane":
  `panesShowing` finds the panes to update, and a pane that lost its directory reloads with
  `refreshCmd`.
- `loadDirectoryCmd(source, path, focusPath)` both reloads (the pane's own location; use
  `reloadCmd(focusPath)`) and navigates (another path, or another source: Sync Panes copies
  the active pane's source, favorites go back to `localFS{}`). The pane only moves once the
  listing succeeds, so don't set `pane.source` or `pane.path` yourself before loading.
- Directory reloads pass an optional `focusPath` so the cursor can be restored to a specific
  entry after the reload (e.g. focus the newly created folder, or the parent's own path when
  navigating up via `..`).
- Dialogs are modals on the stack, never flags on the model. A yes/no question or a text prompt
  is `newConfirmModal` / `newInputModal` with a callback; anything else is a new type
  implementing `modal` in its own `modal_*.go` file, opened with `m.openModal`. Results that
  arrive for a modal later (like `previewDoneMsg`) are matched to it in `Update`'s result
  switch, so a stale one is ignored.
- A dialog that arrives asynchronously (from a command result) and that a key can answer for
  good embeds `keyGuard` and is opened with `m.openBelow`.
  The exception is a result's question about the dialog on top, which may go over it with
  `m.openModal` after `arm` (the drive picker's "run it in the terminal?"): below the picker it
  would stay hidden until the picker closed, and the picker types no text, so only stray keys
  could reach it, which the armed guard holds back.
- Keys are `tea.KeyPressMsg`. Commands are actions; a modal or the pane matches
  `msg.String()` against Bubble Tea's key names (`"enter"`, `"alt+c"`); a key that types
  something has `msg.Text` set (any script; `String()` then returns the text, and `"space"`
  for a space). Text fields are `bubbles/textinput`; pastes arrive as `tea.PasteMsg`.

## The GUI module (`gui/`)

`twin-gui` is Twin in a window of its own: the same model and `Update`, run by a `Session`
(`internal/twin/session.go`), its rendered frame drawn as a grid of cells (`internal/cellgrid`) by
[go-gui](https://github.com/go-gui-org/go-gui) (immediate-mode, CGO-free, v0.102.0 with one patch,
carried on a fork: see "The go-gui fork" below). It lives in `gui/`, a nested module (`github.com/meirka8/twin/gui`) with its
own `go.mod` and `go.sum`, a `require github.com/meirka8/twin v0.0.0` and `replace
github.com/meirka8/twin => ../`. Nested, so that go-gui and what it brings (go-glyph, purego, xgb,
dbus, go-text, and newer versions of x/sys, x/text, x/image, x/sync, regexp2 and goldmark than the
root pins) never enter `twin-fm`'s `go.mod`, `go.sum` or binary: a change in `gui/` must leave
`git diff -- go.mod go.sum` at the root empty. The host itself imports godbus (`scheme.go`), which
go-gui brings anyway. Go's `internal` rule lets the nested module import
`internal/twin` and `internal/cellgrid`, since its path is below the root module's. `twin-gui`
therefore runs Twin's code on the GUI module's versions of the shared dependencies; `go test
github.com/meirka8/twin/internal/...` run inside `gui/` runs Twin's own tests on them (about 2
minutes).

```bash
cd gui                                      # everything below runs here: the root's ./... does not see this module
go build -tags prod ./cmd/twin-gui          # the build: without the tag F12 opens go-gui's inspector over the grid
go vet ./... && go vet -tags prod ./...     # both tag sets
go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 run ./...   # finds ../.golangci.yml by itself
go test -race ./... && go test -race -tags prod ./...   # keys_prod_test.go is of the tagged build only
go mod tidy -diff && go mod verify
go test github.com/meirka8/twin/internal/...            # Twin's own tests on this module's versions
```

The tests never open a window: `TestMain` (`helpers_test.go`) unsets `WAYLAND_DISPLAY`, `DISPLAY`
and `GOGUI_WAYLAND` (and calls `twin.ChildMain(twin.TerminalRole)` first, the test binary being a
program built on `internal/twin`, and sets `$TERMINAL` to `/bin/false`, so that no terminal
emulator of the machine starts either), and everything is drawn on `gui.NewTestWindow` and go-gui's `soft` backend, into
memory. Run them with the display variables unset all the same. They need a monospace font where
go-glyph looks (the system's and the user's font folders, no fontconfig): DejaVu Sans Mono is what
CI installs, and the tests that draw with the machine's fonts fail with `needsFont` without one
(`TestHebrewIsDrawnInAPlainFace` and `TestMissingFontIsSaid` also want DejaVu Sans, of the same
package, `fonts-dejavu-core`).
They assert positions, sizes and pixels of rectangles, never a width a font measures. No test
talks to a D-Bus of the machine: `TestMain` unsets `DBUS_SESSION_BUS_ADDRESS`, `newApp` has no
colour scheme source (only `Main` gives it the portal's), and the portal's conversation is tested
against a bus the test plays over a pipe (`fakeBus`, `scheme_test.go`).
`TWIN_GUI_SHOTS=DIR` makes `TestGoldenFrameRenders` and `TestPicturesOnTheScreen` save their
pictures there, and `TestBidiScenes` (skipped without it) draws folders of Hebrew and Arabic
names through real sessions at scales 1 and 1.5, for the eye. `TestBidiTables` holds the tables
of `internal/cellgrid`'s reordering to `golang.org/x/text/unicode/bidi`, which is why `gui/go.mod`
requires x/text directly: its tables are of the Unicode of the Go that builds it (15 with Go 1.26,
17 with 1.27), so with an older one only the code points that version has are compared, and with a
newer one the test fails until the file is made again. The live tests read the screen through
`live.text()`, the frame in the order it is written in, and click where the window drew a cell
(`live.cell`, `drawn`): the window's own grid has right-to-left text turned round. `liveHooks.frame`
rewrites the text of every frame the window gets (`countingSession.Frame`): the scene of names all
read from the left is the same session with its right-to-left fields marked left-to-right. CI's `gui` job runs
all of the above ("Commands").

`gui/cmd/twin-gui/main.go` calls `twin.ChildMain(twin.TerminalRole)` and then `host.Main`. Everything else is
`gui/internal/host`:

- `host.go` — the package's rules (the comment at the top) and its constants: the font without a
  `[gui]` setting (`fontFamily` "monospace", which go-glyph resolves itself, `fontSize` 14 logical
  pixels, 10.5 points), the window's colours before Twin names its theme's and for a frame with no
  `Look` (`defaultFG`, `defaultBG`), the grid the window opens at and the
  smallest it asks for, `closeTimeout` (5 s), `gridID` (the ID of the container that holds the focus) and `canvasID`
  (the canvas's in it), and `appID` ("twin-gui": the desktop entry's name, given to go-gui as
  `WindowCfg.WMClass`, which is xdg_toplevel's app_id on Wayland and WM_CLASS on X11;
  `TestWindowAppID`).
- `app.go` — `Main(args, stdout, stderr) int` (flags `--version`, `--help`; exit code 2 with "no
  display" when neither `WAYLAND_DISPLAY` nor `DISPLAY` is set, before any window is made) and
  `app`, the window with its session behind the `session` interface (`Send`, `Frame`, `Painted`,
  `Notify`, `DragTried`, `DragPaths`, `DragStarted`, `SetLight`, `RequestQuit`, `Done`, `Close`; `*twin.Session`, or a test's fake). `run(loop)` runs
  `backend.Run` on the main goroutine, catches SIGTERM, SIGHUP and SIGINT, recovers a panic of the
  loop (the stack only for a `runtime.Error`) and reports through `report`, once: exit code 1 for a
  session that did not open or close cleanly, 2 for a failure of the window. `init` is `OnInit`:
  it opens the session (`open`, a field for the tests) with `NerdFont` from `drawsNerdFont` (a
  layout of a few Nerd Font symbols: each must have a glyph) and `Light` from the desktop's colour
  scheme (`awaitScheme`, below), takes the look of the session's first frame (the config's font,
  and the theme's background as `Window.Config.BgColor`), sends the size and
  true colour, and starts the goroutine that waits for `Done`. It names no background: the
  window's own is the theme's. `closeSession` is the only caller of
  `Session.Close`. `wake` / `waker` pass the session's `Wake` on; `closeRequest` is the close
  button; `view` is the grid: a container (`gridID`; focusable, `AcceptsTextInput`, which is what
  starts the input method and which a canvas does not have) around the one canvas (`canvasID`);
  `placeIME` puts the input method's rectangle on the first cell of the last row; `resize`
  measures the cell and sends `tea.WindowSizeMsg` only when the count of columns or rows changes;
  `version` is the canvas's `VersionFn` (the frame's `Seq`, and `gen` plus the pictures' `gen` plus
  `gui.ImageRegistryGen()`, so a new cell, a picture that came or went and an image go-gui let go
  of draw again); `onDraw` draws, says once when a frame
  is not drawn whole (`Grid.Skipped`, `Truncated`) and queues `Session.Painted`. The session is
  opened with `Kitty`, `Graphics` (`pics.take`) and what a picture is sent as (`PicturePixels`
  `picturePixels`, `PictureSide` `pictureSideMax`, `PictureUncompressed`); `resize` sends the size
  again when the cell's pixels changed, which is how Twin learns the new cell
  (`TestCellChangeIsSaid`); `pictureRefused` says the first picture that is not drawn on stderr
  and, in a line, through `Session.Notify`, from the pictures' goroutine; `loopEnded`
  frees the pictures. Input: `onKeyDown` and
  `onMouseDown` are the container's (go-gui would move the focus for an unconsumed Tab, and marks
  a press handled as it focuses the grid). How the window looks is the frame's `twin.Look`:
  `version` hands every frame's look to `setLook`, which keeps only its font (`want`, a
  `lookFont`) and, when that changed, marks it stale and runs `resize` (and
  `Window.InvalidateLayout`, for the input method's rectangle); `resize` then calls `fonts`
  (`fontsOf` with the backend's catalogue, `gui.ListSystemFonts`; the renderer's `faces`; a family
  asked for that is not installed is said once, on stderr and through `Session.Notify`) and
  measures the cell of that font. The colours are never kept: `renderer.setFrame` takes them from
  the frame it parses and `onDraw` sets `Window.Config.BgColor` to that frame's background, which
  go-gui reads after the pass as it draws what the pass made; the grid and its canvas have no
  colour of their own. The desktop's colour scheme: `Main` sets `schemes` (`portalScheme`) and
  calls `watchScheme` before the window is made; `setScheme` keeps the last report (`light`,
  under `mu`, which `init` reads as it opens the session) and tells an open session a change
  (`SetLight`); `awaitScheme` is the window's start waiting for the first report, `schemeWait`
  (150 ms) at most since the bus was asked. `onEvent` (the window's `OnEvent`) takes what no shape
  handles: characters, key ups, releases, moves, scrolls, `EventUnfocused` / `EventFocused`
  (`away`). `key` runs `keyboard.keyDown` and sends or pastes (`paste`: `Window.GetClipboard` as
  one `tea.PasteMsg`; more than `pasteMax`, 256 KiB, is refused whole with a notice through
  `Session.Notify`, never cut), `mouse` runs `pointer.event` and sends at once, and then asks what to
  drag when the move makes the press a drag (`drag.go`); files dropped on the window
  (`EventFileDropped`, which go-gui sends on macOS only) are ignored by name; `copy` is the session's
  `Clipboard` (queued to the window's thread, `Window.SetClipboard`). Everything goes through
  `send`, which says a refusal other than `ErrSessionEnded` once. `exit`, `closeWait`, `loopWait`,
  `startDrag` (`Window.StartFileDrag`: no test starts a drag) and `now` are fields for the tests.
- `metrics.go` — `metrics`: the `font` (family and size in logical pixels) and its cell (the
  advance of "M" by the line height) in whole device pixels
  for one scale, the font's own advance and ascent, the stroke thickness and where an underline and
  a strikethrough go, and `mono`: every printable ASCII character is as wide as "M" (`uniform`,
  asked once a measure), so none needs fitting. `measure(tm, scale, font)` measures, or guesses
  with no text measurer (0.6 by 1.2 of the size), and `newMetrics(tm, scale)` is it for `defaultFont`;
  `gridSize(w, h)` is the columns and rows of a window in logical pixels, `px(v)` a device length
  in the logical pixels go-gui draws in.
- `render.go` — `renderer`: `setFrame` parses a frame into its grid only when `Seq` differs,
  `draw(canvas)` draws it: pictures, backgrounds (one rectangle a run, those of the window's own
  colour left out), marks, then text, each cluster alone at its cell. `canvas` is the six calls
  used of `*gui.DrawContext` (a recorder in the tests). `fg` and `bg` are the window's own colours
  under the frame parsed (`windowColors(f.Look)`), what `resolve` gives a cell with none of its
  own. `place` is how a cluster is drawn (a `placing`, remembered by text, typeface and cells in
  `fit`): the family, when the main font lacks it and `faces` finds one (`fonts.go`), how much
  smaller, when it is wider than its cells, and how far down, so that its baseline is the row's
  whatever the family's ascent. An ASCII character skips it only while the font is `mono`. The
  placings are thinned between frames, never inside one: at the top of `draw`, once `fit` holds
  `fitCacheMax` (4096), it becomes `fitOld` and starts empty, and `place` takes back from
  `fitOld` what the frame asks for without measuring; so a frame of more clusters than the bound
  is measured once, and what no frame uses any more is gone two thinnings later.
  `parses`, `draws`, `skipped` and `truncated` are read by `app` and the tests.
  When the frame's look asks (`twin.Look.Bidi`; a frame with no look does not), `setFrame` calls
  `cellgrid.Grid.ToVisual` right after `ParseInto`, with the renderer's own `cellgrid.Bidi`:
  right-to-left text is then in the order it is seen in, and nothing of the drawing knows
  (`TestRightToLeftIsDrawnInVisualOrder`, `TestDrawingHebrewAllocatesNothing`).
  Pictures: `placeholders` takes a run of placeholder cells apart into stretches that go on from
  one another (`placed`: `Cell.Placement`, then the picture held under that id, the cell inside
  its grid), `tile` joins stretches of the same columns in rows that follow into a `tile`, and
  `pictures` draws each tile with one `ImageClipped`: the whole picture at the one place its
  grid's first cell gives (`fitPicture`: fitted into `cols`×`rows` cells with its shape kept,
  centred, on whole device pixels, as a terminal fits a virtual placement), clipped to the tile's
  cells, the clip `clipInset` inside them because go-gui rounds a clip outwards (the tests hold
  it to `clipOf`, a copy of go-gui v0.102.0's internal `gpu.ClipRect`: the soft backend alone
  would pass without the inset, and `TestClipRoundingIsGoGUIs` fails when the pinned version
  changes, so that the copy is read again). go-gui draws a
  canvas's images under its rectangles whatever the order of the calls, so a tile's background is
  drawn only beside the picture. `pictureFilter` is linear, as a terminal smooths a picture, but
  for a tiny one (`tinySide`, 128 pixels) enlarged `tinyEnlarged` (4) times or more, which is
  nearest. A placeholder with no picture held is its background. `TestPictureCellsOutOfPlace`
  holds the tiles to cells that go on from one another.
- `pictures.go` — the pictures Twin sent (the header comment has the rules): Twin is asked for
  `picturePixels` (2^23: a picture that fills 3840×2160 device pixels is sent pixel for pixel),
  no side over `pictureSideMax` (4096, all go-gui registers) and a PNG that is not compressed
  (in this process the bytes cost nothing; compressing 8 megapixels costs Twin half a second and
  the window a quarter). `pictures.take` is the session's `Graphics` and only queues the bytes;
  one goroutine at a time (`work`, in `round`s) reads them in order with `twin.DecodeGraphics`
  (`read`) and runs each command (`run`): a deletion frees, a picture is bounded
  (`decodePicture`: `pngBytesMax`, the PNG header's size against `picturePixels` and
  `pictureSideMax`), decoded here by `image/png` (go-gui's `RegisterEncodedImage` takes 16 MiB of
  PNG at most), its pixels given to go-gui as they are (`pixelsOf`: no copy of an opaque 8-bit
  picture) by `gui.UseImage` under a name used once (`pictureSerial`), and held by id (`hold`),
  the oldest let go past `picturesMax` (8) or `pictureBytesMax` (64 MiB: two of the largest).
  go-gui's registry is budgeted and lets go of what it used least: `setRegistryBudget` gives it
  `registryBudget` (what is held here and its own 32 MiB), and `get`, the renderer's lookup,
  registers a picture again should it be gone, and returns it without its pixels, so that the
  renderer, which keeps what it looked up from frame to frame, never keeps a deleted picture's. A picture a later command of the batch deletes,
  replaces or loses is not decoded. A write that cannot be read, or more than `pendingBytesMax`
  (128 MiB) waiting, forgets everything held (`forgetAll`): blank, never a wrong picture; on
  an overflow the write that came last is kept. `refuse` says the first refusal (`refused`, the
  app's `pictureRefused`). A panic in a decoder is recovered there (`read`, `run`); one anywhere
  else in the reader ends that goroutine and `crashed` starts another, which forgets everything
  held, and after `crashesMax` (3) within one busy spell gives pictures up, which is said whatever
  was said before; no call of go-gui's is made with
  the lock held but under a defer. `gen` grows with every change and `changed` (the app's
  `wake`) has the window draw again; `close` frees everything. `parse`, `decode` and `bytesMax`
  are fields for the tests.
- `boxdraw.go` — U+2500 to U+259F as rectangles: `boxArms` (the weight of each character's four
  arms, checked against the Unicode names by `TestBoxArmsTable`), `drawLines` (light and heavy),
  `drawDouble` (all-double), `drawCorner` (rounded corners: a quarter circle and two strokes),
  `drawBlock` (halves, eighths, quarters, shades). `boxDrawn(r)` is false for the dashed lines, the
  diagonals and single/double mixes, which are drawn as text with the cell declared to go-glyph.
- `palette.go` — `indexed(n)` (0 to 15 a fixed palette, 16 to 255 xterm's cube and greys),
  `lookColor` and `windowColors(look)` (the look's text and background, an indexed one as a cell
  of that colour; `defaultFG` / `defaultBG` for no look), `resolve(style, winFG, winBG)`: the
  colours drawn, through `cellgrid.Style.Resolve` for Reverse, Faint as a blend.
- `fonts.go` — the fonts (the header comment has what go-glyph does by itself and the rules).
  `font` is a family as go-glyph knows it and a size in logical pixels (`pointPx`: a point is 4/3
  of one); `catalogue` is the families installed by lower-case name (go-glyph is exact about
  case), nil when the backend lists none; `fontsOf(lookFont, catalogue)` gives the font, the
  families to fall back on (the config's, then `fallbackFamilies`, of those installed, each once,
  without the main one; a generic name such as `sans-serif` counts as installed) and the families
  asked for that are missing.
  `faces` chooses the family of a cluster: `family(text, wide)` is "" for one the main font has,
  for a private-use character (an icon: go-glyph ranks the icon fonts) and for one no family of
  the list has; else the first family that `has` it, which lays the cluster out in the family and
  wants every glyph from the family's own file (`glyph.Item.FontPath`, `fileOf`: the file a space
  is drawn from) and none the missing-glyph box. A cluster of two cells is asked of the config's
  families only (`own`): the built-in ones have no ideograph, and a folder of Chinese names would
  ask each of them about every character. A family that is the main font under another name is
  left out.
- `scheme.go` — the desktop's colour scheme (the header comment has the rules, and why go-gui's
  own `SystemAppearance`, which runs `gsettings`, is not used): `portalScheme` is the
  `schemeSource` of the settings portal, `watchPortal(ctx, dial, answerIn, report)` its
  conversation on a connection of its own (godbus: `Auth`, `Hello`, `AddMatch` for
  `SettingChanged` first, then `ReadOne`, or `Read` on an older portal, within `schemeTimeout`,
  2 s). A signal is never believed, only taken as a hint (`appearanceHint`: the portal's member,
  at the portal's path, for the appearance namespace, whoever sent it and whatever it says) to
  read again: the scheme is always the answer to a read, which the bus routes to the portal's
  owner. The connection's signal handler is `hints`, which keeps nothing: any number of hints
  are one mark in a one-slot channel. After the first answer the watcher only waits in its
  loop: a read runs on a goroutine of its own, one at a time, its answer in a buffered channel,
  no two beginning within `hintPause` (100 ms); a hint that comes while a read is under way, or
  before its answer is taken, is read again (`again`), since a portal may answer with the value
  of before a change it has signalled already. Nothing is assumed of the order of signals and
  answers. A scheme is reported when it differs from the last. `schemeOf` reads the value
  (1 dark, 2 light, anything else none: dark). `sessionBusAddress` is the `unix:` entries of
  `$DBUS_SESSION_BUS_ADDRESS`, else the socket `bus` of `$XDG_RUNTIME_DIR`: no other transport
  is ever dialled (godbus would connect to a `tcp:` or `nonce-tcp:` host), and nothing is run to
  find or start a bus. No bus, no portal or no answer is no scheme, said nowhere.
- `keys.go` — the keyboard (the header comment has what go-gui sends for a press and the rules):
  `keyboard.keyDown(e)` and `keyboard.char(e)` are the whole translation, pure but for the key
  down that waits for its character (`typing`, `key`, `mods`; `reset` on key up and focus loss).
  A key down is the message for a named key (`namedKeys`) and for a chord (Ctrl, Alt or Super
  held: `commandMods`), with `chordCode` of go-gui's `KeyCode`, which on a Hebrew or Russian
  layout is already the Latin letter; with AltGr, or for a key with no code, of `TypedKey` and
  `TypedModifiers`. Any other key down sends nothing: its character event is the message, with
  `Text` (the keypad's keys keep their code, `keypadKeys`; a letter outside ASCII gets
  `BaseCode`), and a character event with Ctrl, Alt or Super is dropped, so a chord never types
  whatever the backend sends after it. The text of a character event is a key press for each
  grapheme cluster (`typedKey`, cut by `ansi.FirstGraphemeCluster` as `cellgrid` cuts a frame;
  `tea.KeyExtended` for a cluster of several characters), which is how a terminal sends what an
  input method commits; never one key press with the whole text, which Twin would read as the key
  of that name (`Key.String` is the text: a commit of "delete" would be Delete), and never a paste.
  `BaseCode` and the keypad's code on a key press that has text are for fidelity with a Kitty
  terminal: nothing of Twin's reads them yet. `pasteKey` is Ctrl+Shift+V and Shift+Insert
  (`keyPaste`); `notKeys` are the modifier and lock keys; `teaMods` leaves AltGr out; `typedText`
  drops control characters.
- `mouse.go` — the mouse (the header comment has the rules): `metrics.cellAt` is the cell under a
  point in logical pixels, kept within the grid (`edgeSlack` for X11's divided pixels);
  `pointer.event` turns a press, release, move or scroll into `tea.MouseClickMsg`,
  `MouseReleaseMsg`, `MouseMotionMsg` (only with a button down and only on a new cell) and
  `MouseWheelMsg` (one for every `wheelLines` lines, added up per axis in `wheelY` / `wheelX`,
  dropped after `wheelPause`, a turn or a leave, at most `wheelBurst` an event), with Shift, Alt and
  Ctrl; `blur` releases the buttons down when the keyboard is lost or the grid has no cell left,
  and a move whose `Modifiers` no longer name a button that is down releases it (on Wayland no
  release comes once the compositor took the pointer). `pointer.press` (its number `n`, cell,
  place, time, `down`, `asked`) is the last press, which a drag starts from (`drag.go`): `down` is
  true only while the button is. No double click is made up: Twin tells one from two clicks.
- `drag.go` — dragging files out of the window (the header comment has the rules; Wayland only,
  through the fork's `Window.StartFileDrag`). `pointer.dragDue(e)` is the gesture: a move
  `dragThreshold` (8 logical pixels, GTK's) from the last press, which is the left button's,
  made with no Shift, Ctrl or Alt, still down and the only button down; once a press
  (`press.asked`). `app.dragOut` then tells Twin that the press became a drag attempt
  (`Session.DragTried`, on the window's thread, so that it is ahead of any later click: the click
  after such a press is never its double click, whether or not the drag starts; for every such
  press, also once `dragging.unsupported` is set, when nothing more is asked) and asks
  `Session.DragPaths` for the press's cell on a goroutine
  of its own (it can take a second; `drag.asks` counts those on their way) and
  `Window.QueueCommand` brings the answer to the window's thread, `app.dragAnswer`: dropped whole
  when another press came since (`press.n`), silent for `twin.ErrNothingToDrag` and a session that
  ended, any other refusal through `Session.Notify`, nothing handed over when the button is no
  longer down; then `dragBound` (`dragPathsMax` 1000 paths; `dragLineMax`, 4096 bytes for a URI
  and its CR LF, which is PIPE_BUF: the fixed fork writes the list a line a write, so a list its
  reader does not get all of ends between two lines, never inside a path; `dragListMax`, 64 KiB
  of URI list as `gui.FileURI` makes it, what a pipe usually takes at once; more is refused
  whole) and `startDrag` with `gui.DragCopy` only and no `OnDone`. When it starts, the
  button is released for Twin (`pointer.blur`), Twin is told (`Session.DragStarted`, which forgets
  the click) and the note is shown. `gui.ErrFileDragNoPress` is silent,
  `gui.ErrFileDragUnsupported` (X11) is said once a run and stops the asking
  (`dragging.unsupported`), `gui.ErrFileDragBusy` is said (the fixed fork's Wayland backend never
  answers it; the case stays as defence). Twin's rules of what may be dragged
  are in `internal/twin/drag.go` and `drag_screen.go`, never here.
- `version.go` — `versionLine`: the linker's `version`
  (`-X github.com/meirka8/twin/gui/internal/host.version=...`), else the commit from the build info,
  which names the gui module.

Rules a change must keep:

- **No test opens a window**, and none depends on a display: `gui.NewTestWindow`, the `soft`
  backend, and `TestMain`'s unset variables. `backend.Run` is called from `Main` only; tests give
  `app.run` a loop of their own.
- **`Session.Close` exactly once, and never on the window's thread while it runs nor from `Wake`**:
  every way out (Twin quitting, a signal, the loop returning or panicking) goes through
  `app.closeSession`, and the window is closed only after it. The close button only calls
  `RequestQuit`.
- **`Wake` only invalidates.** It runs on the session's goroutine and must never wait: `wake`
  leaves a mark in a one-slot channel, and `waker` calls `Window.InvalidateRender` (on X11 waking
  go-gui's loop can wait for the server). Nothing of the renderer is touched outside the window's
  thread; the frame is pulled there by `version`.
- **The session is opened in `OnInit`**, not before the window: the fonts are known only then
  (`NerdFont` is fixed at `NewSession`), and a window go-gui could not make (it exits by itself
  with no GPU context, and panics otherwise) has then opened no session that would need closing.
- **`Painted` follows a draw**: `onDraw` queues it through `Window.QueueCommand` with the `Seq` of
  the frame it drew, so it runs on the loop's next pass, after the pixels are shown and after the
  events dispatched meanwhile were sent; a pass that draws what go-gui kept tells Twin nothing.
- **A frame is drawn in its own colours, whole.** The window's own colours are the theme's, which
  every frame carries (`twin.Look`); the renderer takes them with the frame it parses and the
  window is cleared with that frame's background, set in `onDraw`. Never keep a look's colours
  between frames, and never give the grid or its canvas a colour: `TestFrameIsDrawnInItsOwnColours`
  and `TestThemeSwitchDrawsNoMixedFrame` (every picture the window shows while the desktop turns
  light and dark) fail when the clear colour comes a draw late.
- **The window's start waits for nothing but `schemeWait`.** The bus is asked on its own
  goroutine, before the window is made; a slow or missing bus is no scheme, and a late answer is
  a change (`TestSchemeNeverHoldsTheWindow`).
- **Only a unix socket is dialled, and no signal is believed.** The bus's address comes from the
  environment (`TestSessionBusAddress` has every transport), and any client of the bus can send
  this connection a signal: the scheme is only ever what the portal answers
  (`TestPortalScheme`, `TestAppearanceHint`).
- **The portal's watcher never waits in a read and keeps no signal**: a read is on its own
  goroutine, a hint is a mark, and a hint during a read means one more read, whatever order the
  portal answers in (`TestPortalSchemeStaleAnswer`, `TestPortalSchemeFlood`,
  `TestPortalSchemeSilentPortalFlood`, `TestHintsKeepNothing`). Do not order hints against
  answers by godbus's sequence numbers: a portal may answer a read with a value older than a
  signal it has sent.
- **The placings are never forgotten inside a frame**: measuring a cluster costs a layout or
  several, so a frame must be measured once however many clusters it has
  (`TestPlacingsOutliveALargeFrame`).
- **The font's advance of another family lays nothing out either**: a cluster drawn in a fallback
  family is placed at its cell and fitted to it like any other, its baseline on the row's
  (`TestFallbackIsDrawnOnTheGrid`, `TestHebrewIsDrawnInAPlainFace`).
- **Positions are whole device pixels.** A cell is a whole number of them at any scale (go-gui
  draws in logical pixels, 1.25 or 1.5 of a device pixel on a scaled display), every rectangle and
  cluster is at column × cell width, row × cell height, and a font's advance never lays anything
  out: `TestCellGeometry`, `TestBoxDrawingJoins` and `TestGoldenFrameRenders` hold it at whole and
  fractional scales.
- **Box drawing and block elements are rectangles** that reach their cell's edges in the same
  bands in every cell, never glyphs, so borders join and half-block pictures have no seams.
- **A picture is drawn only where a placeholder cell names an image held**, at the place its
  grid's first cell gives, clipped to whole cells: nothing here knows what a dialog or a scroll
  is, and nothing of the protocol is parsed in `gui/` (`twin.DecodeGraphics`,
  `cellgrid.Cell.Placement`). A cell whose picture is not held is blank, an id names one picture
  at a time, and what cannot be read forgets everything rather than guess. Text of a file never
  makes a placeholder cell (Twin's `unsafeRune`; `TestLivePictures` holds it in the window, with
  a file's name and text that carry one). `Graphics` only queues: decoding is never on the
  session's goroutine, nor on the window's thread.
- **Nothing is drawn or parsed twice**: `setFrame` by `Seq`, `onDraw` only when go-gui's canvas
  cache misses (`TestRedrawOnlyOnChange`), and the renderer allocates nothing per frame
  (`TestDrawAllocatesNothing`, `TestDrawingPicturesAllocatesNothing`; `allocsPerRun` takes the
  least of a few tries, since a session a test before closed may still have a command ending). A pass with nothing new still costs go-gui's own work, about 5 ms
  at 200×60 (see `version`).
- **Build with `-tags prod`**; a test of what the tag changes goes in a `//go:build prod` file
  (`keys_dev_test.go` is its counterpart: `inspectorTakesF12`).
- **One message a press, and a chord never types.** Text comes only from character events, a
  named key or a chord only from the key down, and which of the two a press is is decided from
  each event's own modifiers, never from what a backend leaves out (both send a character after
  Alt+C). `TestKeyTranslation` presses every key of `twin.BoundKeys()` on the US keyboard of the
  test's model (`keyboard_test.go`; its names are a table of its own) and wants Twin to read
  exactly that key: a newly bound key the model cannot press fails it. The model's German,
  Polish, Hebrew and Russian keyboards are pressed by `TestTypedText` and `TestChordsTypeNothing`.
- **Text is typed a grapheme cluster at a time**, never as one key press with several
  characters: Twin matches a key press by `String()`, which is its text (`TestIMECommit` commits
  "delete" on a file and "enter" in a prompt).
- **A click is sent as its event is handled**, on the window's thread, never through a queue of
  the host's: the session stamps it then, so it goes before the `Painted` still queued for a frame
  drawn meanwhile (`TestClickBeforePainted`). That is strict on Wayland, where the loop reads the
  socket itself. On X11 a goroutine of go-gui's reads the connection, and go-gui runs a pass inside
  a resize event, so a click can follow a `Painted` it came before by a moment; the session's
  half second (`dragRowGuard`) is what makes that safe, and a `Painted` that is late only makes a
  frame younger. Do not add a wait or a queue that could make the moment longer.
- **A drag changes nothing of what Twin is sent**: the moves are only looked at, after their own
  messages went out, so every existing mouse test holds as it is (`dragRig` in `drag_test.go`
  gives every event to the pointer's translation alone too, and compares). Twin is told that a
  press became a drag attempt before it is asked (`DragTried`, on the window's thread, never from
  the goroutine that asks: a second click could overtake it, be a double click and run the
  entry's `[[open]]` program; and for every attempt, on X11 too, where Twin is asked nothing;
  `TestLiveDragTriedAgain`), and is asked once a
  press, off the window's thread, for the press's cell; an answer is used only for the press it
  was asked for, with its button still down, and never kept. Only `gui.DragCopy` is ever offered
  and nothing is done when a drag ends: no `OnDone`. What Twin refuses is never decided again or
  loosened in the host. No test starts a drag: `app.startDrag` is the test's, or go-gui's own on
  a test window, which refuses for want of a window system.
- **The grid keeps the keyboard**: every key down on it is consumed, a click of any button leaves
  the focus there, and `view` gives it back if go-gui dropped it (`TestGridKeepsTheKeyboard`).
  When the window loses the keyboard the buttons down are released for Twin and nothing of the
  keyboard or the wheel is kept (`TestFocusLossReleases`).

The tests of what Twin does with the input run a real session in a test window (`live_test.go`:
`runLive` with `step`s that wait for a screen and then send a backend's events), in the folders
`isolate` makes: one at a time, as a process has one session.

Left to the desktop, and not worked around: the keys a compositor takes before any window sees
them (commonly Alt+F1 and Alt+F2, which are Twin's drive pickers, Alt+F4, Alt+Tab, Alt+Space, the
Alt+F5 to Alt+F10 window keys of GNOME and Xfce, Ctrl+F1 to Ctrl+F4 on KDE, every Super chord,
Ctrl+Alt+F-keys, Print Screen, the input method's own switch keys) and F12 in a build without
`-tags prod`. Taken by the window itself, before the translation: Ctrl+Shift+V and Shift+Insert,
which paste, so a `[keys]` binding of the user's on either never runs, and nothing says so
(DOCUMENTATION.md's "The window (twin-gui)" does). go-gui gives a key on a layout without
Latin letters a Latin identity for letters and digits only, so there a chord on punctuation (Alt+/,
Alt+.) is the key that types that character, not the US position as in a terminal; and a chord on
a symbol the layout has under Shift reads with Shift (Alt+Shift+7 on a German keyboard, as in a
terminal). On X11 without libxkbcommon, go-gui types no Hebrew, Cyrillic or Greek text.

Not there yet: the preedit text of an input method is not drawn (its own window shows it), and its
rectangle is the status line's start, not Twin's cursor; middle-click paste of the primary
selection; right-to-left text in the lists and tables of
dialogs and in messages that hold a name in a sentence (they are not marked by Twin yet, so
`cellgrid`'s rule for unmarked text turns each Hebrew or Arabic word or phrase round where it
stands, at a left-to-right base: a sentence's full stop is at its right, and a name reads
otherwise in a message than in its pane), the joining of Arabic letters (each cluster is drawn alone), and
the arrow keys of a text field following the visual order;
changing the font's size from the keyboard (Ctrl+plus, Ctrl+minus and Ctrl+0 can be bound in
`[keys]`, so the window does not take them); the 16 colours of `indexed` are fixed, not a
setting; the window opens at the same pixels whatever the font (the config is read after it is
made), and the title bar's light or dark is the desktop's (go-gui's `TitlebarDark` is not
called); a family that has several widths resolves to whichever go-glyph met first (Noto Sans
Hebrew to its Condensed face); pictures shown over more
than 2^23 device pixels or 4096 across (a pane of a window larger than 4K: sent smaller, and
enlarged by the window); dragging files out on X11 (go-gui has no XDND source), a picture of
the files under the pointer while they are dragged, and drops onto the window (go-gui accepts
none on Linux). Every pointer
move still costs a pass of go-gui's (a window with an `OnEvent` has no idle moves).

### The go-gui fork

go-gui v0.102.0 cannot drag files out of a window on Linux. A patch that adds it for Wayland is
carried on a fork, two commits over the v0.102.0 tag, and `gui/go.mod` names the second:

```
require github.com/go-gui-org/go-gui v0.102.0
replace github.com/go-gui-org/go-gui => github.com/meirka8/go-gui v0.102.1-0.20261224200553-3fed121a950c
```

The `require` stays at v0.102.0, so the import paths are go-gui's, `TestClipRoundingIsGoGUIs`
(which reads the `require` line) still holds `clipOf` to that version's `gpu.ClipRect`, and the
packages' dependencies in `.goreleaser.yaml` and the flake's libraries are still those of
v0.102.0's `Dlopen` calls: the patch opens no library (it uses the data device the clipboard has
bound already).

What the fork adds: `gui/file_drag.go` (`Window.StartFileDrag(FileDragCfg{Paths, Actions, OnDone})`,
`FileURI`, `URIList`, `DragCopy`/`DragMove`/`DragAsk`, `FileDragLineMax`, `ErrFileDragUnsupported`,
`ErrFileDragNoPress`, `ErrFileDragBusy`, `ErrFileDragPathTooLong`,
`FileDragDropped`/`FileDragCancelled`), `gui/backend/gl/wayland_drag_linux.go` (a
`wl_data_source`, `wl_data_device.start_drag`; its header comment has the rules), fields of
`wlSeat` in `wayland_input_linux.go`, and their tests, which need no compositor. X11 and every
other backend answer `ErrFileDragUnsupported`. The first commit (8c1357c) is the drag as it was
first written, the second what was wrong with it; never build a window on the first alone. What
the second holds, each with a test in `wayland_drag_linux_test.go`:

- **A list is never cut inside a path.** The list of URIs is written to the receiver's pipe a
  line a write, and no line is longer than PIPE_BUF (`gui.FileDragLineMax`, 4096 with its CR LF;
  `ErrFileDragPathTooLong`), which a pipe takes whole or not at all. So wherever the writing
  stops it stops between two lines: fewer files, never half a path, which would be the path of
  another file or of a folder above. That is a pipe's promise only: a descriptor that is not a
  FIFO is refused (`wlDragPipe`). The first commit wrote the list whole, with a deadline of 5 s.
- **A target cannot make a write wait.** Whether a write blocks is a flag of the open pipe, which
  the target shares (it keeps a descriptor of the write end it handed over, and could clear the
  flag: the loop's thread, or a `Close`, would then wait for it for ever). So `wlDragPipe` opens
  the pipe again through `/proc/self/fd` and writes through that description, which is the
  window's alone. Without `/proc`, or for a target that runs as another user (a pipe is its
  maker's), nothing is served.
- **A drop is not handed an empty list.** As a `send` is handled, as many whole lines as the pipe
  takes are written at once, without blocking the loop; only the rest goes to a goroutine. A list
  that fits the pipe is there before anything can close the pipe.
- **After a drop the writes run on**, with no deadline, until the reader has read or closed its
  end, whether the drag then ends as finished or as cancelled (a target that frees its offer
  without `finish` reads as cancelled, and may read the list afterwards). A drag cancelled with
  no drop has its pipes closed.
- **The writes left open are the seat's, 64 at most** (`wlSeat.dragWrites`, `wlDragWritesMax`),
  whichever drags they are of, so drags that are over leave no more than that behind. Past the
  bound one is closed for the newest: first those asked for before their drag was dropped (a
  look at the list as the pointer came over), the oldest first, and only then a target's read
  made after its drop. All are closed when the seat goes.
- **Only `text/uri-list` is offered.** The list as plain text would be typed by a terminal and
  run a line at a time (`file:///x/a` is also a relative path), and given to a web page's text
  field.
- **A drag is never taken for running** once a button is down on the window again: the next
  start supersedes it (kept while its target reads after a drop, ended as cancelled otherwise).
  A `start_drag` that a compositor ignores (a stale serial: as their sources read, Mutter, KWin
  and Smithay say nothing, and only wlroots cancels the source; not tried on each) would
  otherwise leave every later drag answered `ErrFileDragBusy`, which the Wayland backend now
  never answers.
- **The serial is the press that holds the pointer** (`wlSeat.grabSerial`, `grabButtons`: the
  first button down, counting those go-gui has no name for), and a drag starts with exactly one
  button down.

What the host relies on: `StartFileDrag` is called on the window's thread with a button down;
`ErrFileDragNoPress` when none is; the URIs are made by `FileURI` (every byte but letters, digits
and `-._~/` as `%XX`); the list is written as above. It relies on no end of a drag being reported
(no `OnDone`), refuses a line over 4096 bytes itself (`dragLineMax`), and uses no symbol that the
second commit added.

Moving to a new go-gui version: rebase the fork's commits onto the new tag (or drop the fork if
go-gui has taken an outbound drag upstream, and call its API from `app.startDrag`; then read
how it writes the list, what it offers and when it takes a drag for over), push it, set
the `require` to the new tag, then in `gui/` run `go mod edit
-replace=github.com/go-gui-org/go-gui=github.com/meirka8/go-gui@COMMIT` and `go mod tidy`, which
writes the commit as a pseudo-version. (The fork's `go.mod` keeps go-gui's module path, as a
replacement must, so it cannot be required under its own.) Then do what a go-gui bump needs
anyway: `TestClipRoundingIsGoGUIs` and `clipOf`, the `Dlopen` calls against the packages'
dependencies, the flake's `vendorHash`. CI, goreleaser and Nix fetch the fork like any module, so
it must stay public; `proxyVendor` in `flake.nix` downloads a replacement module like any other.
To try the host against a fork that is not pushed, leave `gui/go.mod` alone: copy it and `go.sum`
somewhere else, point the copy's two `replace` lines at absolute folders (the fork's checkout,
and this repository's root), and run the commands in `gui/` with
`GOFLAGS=-modfile=/that/copy/go.mod`; golangci-lint does not take that flag, and runs instead
with `GOWORK` naming a `go.work` elsewhere that has `use /…/gui` and the fork's `replace`.

## Releasing

The man page and `CHANGELOG.md` ship in the archives and the deb/rpm; goreleaser's before hook writes
`twin-fm.1.gz` at the repo root (gitignored; the root `.gitignore` anchors `/twin` and `/twin-fm`), since hooks run before `--clean` empties `dist/`. At a
release tag, rename the CHANGELOG's "Unreleased" section to the version and date.

Demos: `demo/*.tape` (vhs) and `demo/setup.sh`, which builds `twin-fm` and a fixture tree in a temp dir with `HOME` and `XDG_*` there. The Demos workflow (`workflow_dispatch` only, `.github/workflows/demos.yml`) renders them to `docs/demo/*.gif` and uploads them as an artifact; commit them by hand. `TestDemoSizes` holds each GIF to 1.5 MiB and all to 6 MiB.

Merging `main` into `dev` (the GUI's trunk): a new `.go` file at the root of `main` moves to `internal/twin/` with
its package line changed to `package twin`; a test that compares `%T` strings expects `twin.X`, not `main.X`; and
a test reaches a root file through `atRoot`.

Every phase ends with a semver tag on `main` (`v0.2.0` for Phase 1, and so on); fixes in
between get patch tags. Only the user tags and pushes.

1. Merge the phase's last PR, then `git switch main && git pull --ff-only`. CI on that commit
   must be green.
2. `git tag -a vX.Y.Z -m "Twin X.Y.Z: <phase name>"`
3. `git push origin vX.Y.Z`
4. Watch the Release run (`gh run watch`, or the Actions tab). `.github/workflows/release.yml`
   calls `ci.yml` (so it stays the one definition of the checks), then goreleaser
   (`.goreleaser.yaml`) builds linux/amd64 and linux/arm64 tar.gz archives with checksums and
   publishes the GitHub release, with notes from the merged PRs. The same run builds the `twin-fm` deb and rpm packages (`nfpms`; programs Twin can use are
   recommends, never depends; `checksums.txt` covers them). Only the release job has
   `contents: write`.
   It also ships `twin-gui` (built in `gui/` with `-tags prod`, version flag
   `-X github.com/meirka8/twin/gui/internal/host.version=...`) for the same two architectures, in an
   archive, deb and rpm of its own (`twin-gui`, with `packaging/twin-gui.desktop`), so twin-fm's
   carry no window libraries. The binary is dynamic (glibc) though built without cgo, and opens its
   libraries at run time: the packages' dependencies are written by hand in `.goreleaser.yaml`, so
   read go-gui's `Dlopen` calls again when its version changes.
5. Check the release page (archives, `.deb`, `.rpm`, checksums, of both programs), then download an archive and run `twin-fm --version`: it prints
   `twin-fm vX.Y.Z` (`twin-gui --version`: `twin-gui vX.Y.Z`). A build without the linker flag (`go build ./cmd/twin-fm`) falls back to
   `debug.ReadBuildInfo`, a pseudo-version in a git checkout (see `versionString` in `internal/twin/main.go`). The flag is `-X github.com/meirka8/twin/internal/twin.version=...`, set in `.goreleaser.yaml`, which builds `./cmd/twin-fm`.

To try the build without publishing: `goreleaser check` and `goreleaser release --snapshot
--clean` (or `go run github.com/goreleaser/goreleaser/v2@v2.20.6 ...`), then delete `dist/`.
The `packages` job of `ci.yml` builds the same snapshot on every push, lists the archive, `.deb` and
`.rpm` contents, and fails if twin-fm's hold `twin-gui` or twin-gui's lack the binary, desktop file or
licence; by hand, `dpkg-deb -I/-c dist/*.deb` and `rpm -qlp dist/*.rpm`. The Nix flake
(`flake.nix`, packages `twin-fm` and `twin-gui`) is built by the `nix` job of `ci.yml`; when `go.mod`
or `go.sum` changes (for `twin-gui`, `gui/go.mod` or `gui/go.sum`), that job fails with the new
`vendorHash` ("got: sha256-..."), which goes into `flake.nix`. `twin-gui`'s is still `lib.fakeHash`:
the job fails until the first run's hash is pasted. Its version is the commit, not the tag.

A tag that failed can be deleted (`git push origin :refs/tags/vX.Y.Z`, `git tag -d vX.Y.Z`),
the problem fixed on `main` and the tag made again; never move a tag that has a published
release, make a patch tag instead.

Tag only commits that are on `main`; never tag from `dev` or a feature branch. `release.yml`
starts with an `on-main` job that fails the run, before CI or goreleaser start, unless the
tagged commit is reachable from `origin/main`; its error says to delete the tag and tag the
merge commit on `main`. The other workflows publish nothing from other branches: `ci.yml` runs
on every branch and only builds and checks, `pages.yml` deploys on pushes to `main` (run its
`workflow_dispatch` from `main` only), `demos.yml` is by hand and uploads an artifact.

## Agent team

Subagents in `.claude/agents/`. The main session orchestrates them (subagents cannot start
each other) and is the only one that commits.

| Agent | Role | Writes |
| --- | --- | --- |
| `architect` | Turns a roadmap item into PR-sized steps: files, keys, tests, docs, risks | nothing |
| `tui-engineer` | View, styles, themes, modals, palette, mouse, command line, previews, golden tests (phases 2, 4 UI, 5, 6) | Go |
| `core-engineer` | fs ops, job engine, trash, undo, fsnotify, compare/sync, find, every `Source` (phases 3, 4 ops, 7) | Go |
| `go-reviewer` | Review of every Go change before commit | nothing |
| `safety-auditor` | Adversarial review of any change that writes, moves or deletes files, or adds a `Source` | scratch only |
| `qa-driver` | Runs the real binary in tmux with isolated `HOME`/`XDG_*` and checks the behaviour | scratch only |
| `docs-keeper` | DOCUMENTATION.md (regenerated table), CLAUDE.md, README, roadmap checkbox and note | Markdown |
| `release-engineer` | CI, golangci config, goreleaser, release workflow, packaging, vhs, benchmarks (phases 1, 8) | config |

The flow for a roadmap item: `architect` plans → the user settles its open questions → an
engineer builds each step (independent steps in parallel, each in its own worktree) →
`go-reviewer`, plus `safety-auditor` when files are written, moved or deleted → `qa-driver` →
fixes → `docs-keeper` → commit. Small fixes skip the architect; nothing skips the review.
