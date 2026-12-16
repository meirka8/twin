package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	tea "charm.land/bubbletea/v2"
)

func main() {
	// Closing the terminal sends SIGHUP, which Bubble Tea does not handle: end the program
	// then too, so that the state is saved.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP)
	final, err := tea.NewProgram(initialModel(), tea.WithContext(ctx)).Run()
	stop()
	if err := saveOnExit(final); err != nil {
		fmt.Fprintf(os.Stderr, "twin: %v\n", err)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "twin: %v\n", err)
		os.Exit(1)
	}
}
