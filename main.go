package main

import (
	"context"
	"fmt"
	"io"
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

// runTwin runs m until it quits or ctx is cancelled (by a signal), then cancels the jobs
// still queued or running and waits up to quitWait for them to clean up, saying on stderr
// if one did not.
func runTwin(ctx context.Context, m model, stderr io.Writer, opts ...tea.ProgramOption) (tea.Model, error) {
	final, err := tea.NewProgram(m, append([]tea.ProgramOption{tea.WithContext(ctx)}, opts...)...).Run()
	if fm, ok := final.(model); ok {
		fm.stopWatching() // A window close ends Run without Quit, which closes the watcher
	}
	// A copy or move still running is cancelled, and removes its temporary file.
	if !m.jobs.stop(quitWait) {
		_, _ = fmt.Fprintln(stderr, "twin: a job did not stop in time; a .twin-copy-* temporary file may be left at its destination")
	}
	return final, err
}

func main() {
	if os.Getenv(markdownChildEnv) == "1" { // A Markdown renderer, nothing else (preview_markdown.go)
		os.Exit(markdownChild(os.Stdin, os.Stdout))
	}
	if len(os.Args) == 2 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		info, _ := debug.ReadBuildInfo()
		fmt.Println("twin", versionString(version, info))
		return
	}
	// Closing the terminal sends SIGHUP, and a shutdown or `kill` SIGTERM, which Bubble Tea
	// does not handle: end the program then too, without asking, so that the state is saved
	// and running jobs are cancelled and clean up.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP, syscall.SIGTERM)
	final, err := runTwin(ctx, initialModel(), os.Stderr)
	hungUp := ctx.Err() != nil // A signal: the terminal may be gone
	stop()
	// The pictures sent through the Kitty protocol go with Twin (preview_kitty.go). After a
	// panic recovered in Update there is no final model, and no goodbye: they stay until
	// the terminal's quota evicts them.
	if fm, ok := final.(model); ok {
		if bye := fm.graphicsGoodbye(); bye != "" {
			if _, werr := io.WriteString(os.Stdout, bye); werr != nil && !hungUp {
				fmt.Fprintf(os.Stderr, "twin: could not delete the pictures shown: %v\n", werr)
			}
		}
	}
	if err := saveOnExit(final); err != nil {
		fmt.Fprintf(os.Stderr, "twin: %v\n", err)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "twin: %v\n", err)
		os.Exit(1)
	}
}
