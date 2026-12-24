// Command twin-gui is Twin in a window of its own: the same file manager as twin-fm, its
// frames drawn as a grid of cells by go-gui. Everything is in internal/host.
//
// Build it with the prod tag, in the gui module (this folder's module, not Twin's):
//
//	go build -tags prod ./cmd/twin-gui
//
// Without the tag go-gui keeps F12 for its inspector, a developer's panel that opens over
// the grid, and Twin never gets the key; such a build is for working on the window only.
package main

import (
	"os"

	"github.com/meirka8/twin/gui/internal/host"
	"github.com/meirka8/twin/internal/twin"
)

func main() {
	// The roles Twin re-executes itself in (the Markdown renderer, the program a terminal
	// emulator runs) come first.
	twin.ChildMain(twin.TerminalRole)
	os.Exit(host.Main(os.Args[1:], os.Stdout, os.Stderr))
}
