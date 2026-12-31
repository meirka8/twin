#!/usr/bin/env bash
# Source this from a demo tape (inside Hide): it builds twin-fm, makes a fixed fixture tree in a
# temporary folder, points HOME and XDG_* at temporary folders so the demo never reads or writes
# the real config or state, and starts in the left folder with the right pane on backup/.
# Run from the repository root. Needs go and python3.
TWIN_DEMO_ROOT="$(pwd)"
TWIN_DEMO_TMP="$(mktemp -d)"
# Build before HOME changes, so go keeps its own caches.
mkdir -p "$TWIN_DEMO_TMP/bin"
go build -o "$TWIN_DEMO_TMP/bin/twin-fm" "$TWIN_DEMO_ROOT/cmd/twin-fm" || return 1
export PATH="$TWIN_DEMO_TMP/bin:$PATH"
export HOME="$TWIN_DEMO_TMP/home"
export XDG_CONFIG_HOME="$HOME/.config" XDG_STATE_HOME="$HOME/.local/state"
export XDG_DATA_HOME="$HOME/.local/share" XDG_CACHE_HOME="$HOME/.cache"
export XDG_RUNTIME_DIR="$TWIN_DEMO_TMP/run"
mkdir -p "$HOME" "$XDG_CONFIG_HOME/twin" "$XDG_STATE_HOME/twin" "$XDG_DATA_HOME" \
  "$XDG_CACHE_HOME" "$XDG_RUNTIME_DIR" "$TWIN_DEMO_TMP/bin"
chmod 700 "$XDG_RUNTIME_DIR"
unset TWIN_CWD_FILE TWIN_SHELL_LEVEL TWIN_COMMAND SSH_AUTH_SOCK
export EDITOR=true VISUAL=true PS1='$ ' LC_ALL=C.UTF-8 TZ=UTC


W="$TWIN_DEMO_TMP/work" B="$TWIN_DEMO_TMP/backup"
mkdir -p "$W/src" "$W/docs" "$W/images" "$B/old"

cat > "$W/src/main.go" <<'GO'
package main

import (
	"fmt"
	"os"
)

// greet says hello to every name given, or to the world.
func greet(names []string) {
	if len(names) == 0 {
		names = []string{"world"}
	}
	for _, n := range names {
		fmt.Printf("hello, %s\n", n)
	}
}

func main() {
	greet(os.Args[1:])
}
GO
cat > "$W/src/util.go" <<'GO'
package main

func clamp(v, lo, hi int) int {
	return min(max(v, lo), hi)
}
GO
cat > "$W/docs/README.md" <<'MD'
# Demo project

A small project to look at in **Twin**.

## Features

- Two panes, one keyboard
- Previews that never leave the terminal
- Archives are folders

```go
fmt.Println("rendered in the viewer")
```

> Press `F3` on any file to read it.
MD
printf 'config = true\nname = "demo"\n[server]\nport = 8080\n' > "$W/config.toml"
printf 'Quarterly report, new version.\nTotals are final.\n' > "$W/report.txt"
printf 'Quarterly report, old version.\n' > "$B/report.txt"
printf 'kept in the backup\n' > "$B/old/notes.txt"
printf 'plain notes\n' > "$W/notes.txt"

python3 -I - "$W" <<'PY'
import sys, struct, zlib, zipfile, os
w = sys.argv[1]
width, height = 160, 96
rows = bytearray()
for y in range(height):
    rows.append(0)
    for x in range(width):
        rows += bytes((x * 255 // width, y * 255 // height, 180 - x * 100 // width))
def chunk(t, d):
    c = struct.pack(">I", len(d)) + t + d
    return c + struct.pack(">I", zlib.crc32(t + d) & 0xFFFFFFFF)
png = b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)) \
    + chunk(b"IDAT", zlib.compress(bytes(rows), 9)) + chunk(b"IEND", b"")
open(os.path.join(w, "images", "gradient.png"), "wb").write(png)
with zipfile.ZipFile(os.path.join(w, "project.zip"), "w", zipfile.ZIP_DEFLATED) as z:
    z.writestr("project/README.txt", "Inside the archive.\n")
    z.writestr("project/data/values.csv", "a,b\n1,2\n3,4\n")
    z.writestr("project/data/notes.txt", "copied out of a zip\n")
PY
# Recent times, so the ages read as days and hours.
find "$W" "$B" -exec touch -d '3 days ago' {} +
touch -d '2 hours ago' "$W/report.txt"

printf '{"favorites":["%s","%s"],"right_dir":"%s"}\n' "$W" "$B" "$B" > "$XDG_STATE_HOME/twin/state.json"
cd "$W" || return 1
