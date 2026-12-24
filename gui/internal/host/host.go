// Package host is twin-gui's window: it runs Twin in a session (internal/twin's Session,
// the model without a terminal) and draws each frame Twin renders as a grid of cells
// (internal/cellgrid) in a go-gui window.
//
// Rules:
//
//   - Twin is the only logic. The window sends it the size in cells, the keys, the text
//     typed and pasted and the mouse as a terminal would (keys.go, mouse.go), and draws
//     what it renders; nothing here knows what a pane or a dialog is.
//   - The session is opened in the window's OnInit, when the backend exists and its fonts
//     can be asked about, so a window that could not be made has opened no session and
//     there is none to close. Only one such failure leaves the process by itself: with no
//     GPU context go-gui prints why and exits with code 1 (backend/gl/gpu_exit.go). Any
//     other is a panic of go-gui's, which run recovers (exit code 2), and no display at
//     all is refused by Main before a window is made. From OnInit on every way out goes
//     through app.closeSession, which is Session.Close once and never on the window's
//     thread while it runs: Twin quitting (Done), the window closing by itself, a signal,
//     a panic of the window's thread.
//   - The window's close button is OnCloseRequest, which only asks Twin (RequestQuit) and
//     never closes the window: Twin asks first while jobs run. The window closes when the
//     session has ended and has been closed.
//   - Wake (the session's goroutine) never waits and touches nothing of the window: it
//     leaves a mark, and a goroutine of the app's (waker) marks the window for a
//     render-only refresh (Window.InvalidateRender). The canvas's VersionFn, read on the
//     window's thread, then tells whether the frame changed. Nothing of the renderer is
//     touched outside the window's thread.
//   - Twin is told of every frame drawn, with the number of the frame that was drawn and
//     after its pixels are shown (Session.Painted, from app.onDraw through go-gui's
//     command queue), and never for a pass that draws what go-gui kept.
//   - A cell is a whole number of device pixels (metrics.go), and every rectangle and
//     glyph is placed at column × cell width, row × cell height: the font's advances never
//     lay anything out (render.go), whichever font a cluster is drawn in (fonts.go).
//   - How the window looks is Twin's to say: its own colours are the theme's and its font
//     is the config's, both carried by every frame (twin.Look). The window says only
//     whether the desktop is light or dark (scheme.go), and draws each frame in that
//     frame's colours, so no frame is ever drawn with one theme's cells on another
//     theme's window.
//   - A picture is drawn at the window's own pixels over the cells that name it: Twin
//     draws it as it does in kitty, as placeholder cells, and sends its pixels through the
//     session's Graphics (pictures.go, render.go).
//   - No window is opened in a test: tests use gui.NewTestWindow and the soft backend,
//     and TestMain unsets the display variables.
//   - The program is built with -tags prod (cmd/twin-gui): without the tag go-gui keeps
//     F12 for its inspector, which opens over the grid, and Twin never gets the key.
package host

import (
	"time"

	"github.com/go-gui-org/go-gui/gui"
)

const (
	// fontFamily is the font's family without a [gui] font: go-gui's default monospace
	// family, which go-glyph resolves from the fonts installed (DejaVu Sans Mono,
	// Liberation Mono, Noto Sans Mono, in that order). fontSize is the text size without
	// a [gui] font_size, in logical pixels: 10.5 points (fonts.go).
	fontFamily = "monospace"
	fontSize   = 14

	// initialCols and initialRows are the grid the window opens at, as near as the cell
	// can be guessed before a font is measured; minCols and minRows the smallest the
	// window is asked to be.
	initialCols, initialRows = 120, 36
	minCols, minRows         = 40, 10

	// closeTimeout is what Session.Close gets to cancel the jobs and end.
	closeTimeout = 5 * time.Second

	// gridID is the ID of the grid, the container that holds the keyboard (focus needs
	// one), and canvasID the ID of the canvas in it (go-gui keeps what a canvas with an ID
	// drew).
	gridID   = "grid"
	canvasID = "cells"

	windowTitle = "Twin"
	// appID names the application to the desktop: the name of its desktop entry
	// (twin-gui.desktop) without the suffix, so that a dock or a task bar shows the
	// window under the entry's icon and name. go-gui's WindowCfg.WMClass is, on Wayland,
	// xdg_toplevel's app_id (and libdecor's, where it draws the frame), and on X11
	// WM_CLASS, instance and class alike.
	appID = "twin-gui"
)

// defaultFG and defaultBG are the window's own colours until Twin names its theme's: the
// window before its session opened, and a frame with no Look (a test's). What a cell's
// Default means is the theme's text and background, which every frame of a session
// carries (twin.Look, palette.go): the window is drawn in the colours of the frame it
// shows, whole, and cleared with them (app.onDraw).
var (
	defaultFG = rgb{0xd7, 0xda, 0xe0}
	defaultBG = rgb{0x16, 0x18, 0x1d}
)

// guiColor is c as go-gui's colour, opaque.
func guiColor(c rgb) gui.Color { return gui.RGB(c.r, c.g, c.b) }
