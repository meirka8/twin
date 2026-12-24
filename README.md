# Twin Manager

[![CI](https://github.com/meirka8/twin/actions/workflows/ci.yml/badge.svg)](https://github.com/meirka8/twin/actions/workflows/ci.yml)

A minimalistic two-pane TUI file manager in Go. The documentation site is at
<https://meirka8.github.io/twin/>. [DOCUMENTATION.md](DOCUMENTATION.md) describes the
keys and what every operation does; the [roadmap](Twin%20%E2%80%94%20Roadmap.md) says where Twin is
going.

F3 and quick view (Ctrl+Q) preview what is under the cursor: source highlighted, JSON laid out,
Markdown rendered, binaries as hex, folders as a tree with sizes, git diffs, images, PDF text,
audio and video details and archive listings. See "Previews" in the documentation.

The command line (`:` or Alt+X) runs a line of your shell in the active pane's folder, with
history, path completion and Alt+Enter or Ctrl+X to type names into it. Ctrl+O drops to your
shell and back. `eval "$(twin-fm --shell-init bash)"` (also zsh and fish) gives a `tw` function
that leaves your shell in the folder Twin ended in, and inside tmux or zellij the shell and the
editor can open in a new pane. See "Command line" in the documentation.

Enter on a zip, a tar or (with 7-Zip installed) a 7z enters it as a folder, and F5 copies out of
it; Alt+F5 packs the selection into a new zip, tar.gz, tar.zst or tar. Alt+F1 and Alt+F2 open a
drive picker that mounts, unmounts and powers off drives through `udisksctl`, and lists the hosts
of `~/.ssh/config`; Alt+S connects a pane to a server over SFTP through your own `ssh`, where you
can browse, view, copy both ways, make folders, rename and delete. See "Archives", "Pack",
"Drive picker" and "SFTP" in the documentation.

Key presets (`[keymap] preset = "mc"`, `"tc"` or `"vim"`) bring the keys you know; `[theme] eza =
true` takes colours from eza's `theme.yml`. A `[[plugin]]` entry runs a program of yours as an
action, with a JSON contract for the folders and the selection it is given and for the notices
and moves it may answer with; Twin never changes a file on a plugin's say. A folder of 100,000
entries is read and drawn in about 70 ms. See "Key presets", "Plugins" and "Theme" in the
documentation, and `man twin-fm`.

## Demos

![The tour: two panes, navigation, quick view and the palette](docs/demo/tour.gif)

Two panes, quick view and the command palette.

![Copy with a conflict dialog](docs/demo/copy.gif)

F5 copies to the other pane; a name that is taken opens the conflict dialog.

![Previews](docs/demo/previews.gif)

Source highlighted, Markdown rendered, a picture in half blocks and an archive listing.

![The command line](docs/demo/cmdline.gif)

`:` runs a line of your shell in the pane's folder, with path completion.

![Archives](docs/demo/archives.gif)

Enter on a zip opens it as a folder, and F5 copies out of it.

## Install

Download an archive from the [releases page](https://github.com/meirka8/twin/releases) and put
`twin-fm` on your `PATH`. The command is `twin-fm`, because Debian ships an unrelated `twin`;
the config and state folders are still `twin/`.

Each release also has `.deb` and `.rpm` packages for amd64 and arm64, named `twin-fm`:

```bash
sudo apt install ./twin-fm_VERSION_amd64.deb      # Debian, Ubuntu
sudo dnf install ./twin-fm_VERSION_amd64.rpm      # Fedora
```

The programs Twin can use (git, ssh, udisks2, 7-Zip, fd, ripgrep, poppler, FFmpeg, tmux, xdg-utils)
are recommended, not required.

`twin-gui` is the same file manager in a window of its own (Wayland or X11): the same keys, config
and plugins, with pictures at the window's resolution (see
[The window](https://github.com/meirka8/twin/blob/main/DOCUMENTATION.md#the-window-twin-gui) in the
manual). It is released separately as `twin-gui` archives, `.deb` and `.rpm` packages; it does not
need `twin-fm`. It needs glibc, and a monospace font such as DejaVu Sans Mono to draw its text.
The archive's binary loads the system's Wayland, xkbcommon and EGL libraries when it starts; the
packages depend on them.

With Nix (flakes enabled):

```bash
nix run github:meirka8/twin                # try it
nix profile install github:meirka8/twin   # install it
nix profile install github:meirka8/twin#twin-gui   # the window
```

An AUR package is coming.

`go install github.com/meirka8/twin/cmd/twin-fm@latest` also works and installs the binary as `twin-fm`.

## Running the Application

The code is a package in `internal/twin/`, started by `cmd/twin-fm`.

```bash
go run ./cmd/twin-fm
```

Or build it first:

```bash
go build ./cmd/twin-fm
./twin-fm
```

## Development

```bash
go test ./...
go vet ./...
gofmt -l .
golangci-lint run
```

CI runs all four on every push, and on pull requests from forks. `golangci-lint` uses the standard
linters, configured in `.golangci.yml`.

The tests run a real move across filesystems only when `TWIN_XDEV_DIR` names a directory on
another filesystem than the temp directory. CI mounts a tmpfs for it; locally, `/dev/shm` usually
works:

```bash
TWIN_XDEV_DIR=/dev/shm go test ./...
```

## License

[MIT](LICENSE).
