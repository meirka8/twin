package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	tea "charm.land/bubbletea/v2"
)

// version is set at release time with -ldflags "-X main.version=...".
var version = ""

// versionString is the version for --version: the tag set by the linker in a release, else
// what the toolchain recorded in the binary: a pseudo-version for a go build in a git checkout,
// else the commit.
func versionString(v string, info *debug.BuildInfo) string {
	if v != "" {
		return v
	}
	if info == nil {
		return "unknown"
	}
	if mv := info.Main.Version; mv != "" && mv != "(devel)" {
		return mv
	}
	var rev, dirty string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			if s.Value == "true" {
				dirty = "-dirty"
			}
		}
	}
	if rev == "" {
		return "devel"
	}
	return "devel-" + rev[:min(len(rev), 12)] + dirty
}

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		info, _ := debug.ReadBuildInfo()
		fmt.Println("twin", versionString(version, info))
		return
	}
	// Closing the terminal sends SIGHUP, and a shutdown or `kill` SIGTERM, which Bubble Tea
	// does not handle: end the program then too, so that the state is saved and running
	// copies are cancelled and clean up.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP, syscall.SIGTERM)
	m := initialModel()
	final, err := tea.NewProgram(m, tea.WithContext(ctx)).Run()
	stop()
	if fm, ok := final.(model); ok {
		fm.stopWatching() // A window close ends Run without Quit, which closes the watcher
	}
	// A copy or move still running is cancelled, and removes its temporary file.
	if !m.jobs.stop(quitWait) {
		fmt.Fprintln(os.Stderr, "twin: a copy or move did not stop in time; a .twin-copy-* temporary file may be left at its destination")
	}
	if err := saveOnExit(final); err != nil {
		fmt.Fprintf(os.Stderr, "twin: %v\n", err)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "twin: %v\n", err)
		os.Exit(1)
	}
}
