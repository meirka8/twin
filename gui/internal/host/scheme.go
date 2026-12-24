package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

// The desktop's colour scheme: light or dark, at the start and whenever it changes, so
// that Twin's theme follows it while [theme] mode is auto (app.setScheme).
//
// It is read from the settings portal, the freedesktop way that GNOME, KDE, COSMIC and
// the wlroots desktops with xdg-desktop-portal all answer: the method ReadOne (Read on an
// older portal) of org.freedesktop.portal.Settings on the session bus, for the key
// color-scheme of the namespace org.freedesktop.appearance, read again whenever its signal
// SettingChanged says something of that namespace changed. The value is a number: 0 no
// preference, 1 dark, 2 light.
//
// go-gui v0.102.0 has a query of its own (gui.Window.SystemAppearance and
// OnSystemAppearance; gui/appearance.go, backend/gl/appearance_x11.go), which is not
// used: it runs the program gsettings, found through PATH and with no time limit, for the
// first value and keeps a "gsettings monitor" child for the changes; it reads GNOME's key
// (org.gnome.desktop.interface color-scheme), which only desktops that mirror their
// setting there keep right; and it takes GNOME's "default", which is "no preference", for
// light, so a window on a desktop that says nothing would turn light. The D-Bus client
// (godbus) is in the program already, through go-gui's accessibility and input method.
//
// Rules:
//   - It never holds the window up: the bus is asked on a goroutine of its own, started
//     before the window is made, and the window's thread waits for the first answer for
//     schemeWait at most, counted from that start (app.awaitScheme), which in practice
//     is no wait at all. An answer that comes later is a change like any other.
//   - No bus, no portal, a portal without the setting, a bus that does not answer within
//     schemeTimeout or one that goes away: no scheme, said nowhere, and Twin keeps the
//     dark theme it starts with, as before there was any of this. Nothing is started to
//     find a bus (no dbus-launch): the address is $DBUS_SESSION_BUS_ADDRESS, or else the
//     socket bus of $XDG_RUNTIME_DIR when it is there.
//   - Only a unix socket is ever dialled. godbus would also connect to a tcp or nonce-tcp
//     address (a host on the network, with no time limit, and for the latter read a file
//     the address names and send it), and the environment is not trusted that far: of a
//     list of addresses only those of the unix transport are kept.
//   - A SettingChanged is only a hint that the scheme may have changed, never the scheme:
//     any client of the bus can send one to this connection, with any value, and nothing
//     says a signal is the portal's. So the value is always the answer to a read, which
//     the bus routes to whoever owns the portal's name, and a scheme is reported only
//     when it differs from the one reported last.
//   - Nothing is assumed of the order of a hint and an answer: a portal may answer a read
//     with the value of before a change whose signal it has sent already. So a hint that
//     comes while a read is under way, or before its answer is taken, is always followed
//     by another read, and the last word is a read made after the last hint.
//   - Hints are never kept: the connection's signal handler (hints) only leaves a mark,
//     one for any number of them, so a flood from another client costs no memory, and
//     the reads are one at a time, on a goroutine of their own (the watcher never waits
//     in one), and no two begin within hintPause, however the hints come.
//   - "No preference" is dark too: Twin's default.
//   - The connection is this file's own, closed when the window's loop ends.
//   - No test talks to a real bus: TestMain unsets the address, the app's tests give a
//     source of their own, and the portal's conversation is tested against a bus the test
//     plays itself over a pipe.

// scheme is the desktop's colour scheme.
type scheme uint8

const (
	schemeNone  scheme = iota // No preference, or nothing to ask
	schemeDark                // Prefer dark
	schemeLight               // Prefer light
)

// schemeSource reports the desktop's colour scheme: once as soon as it is known, then
// at every change, in order, until ctx ends. It returns when there is nothing more to
// learn, and never says why.
type schemeSource func(ctx context.Context, report func(scheme))

const (
	// schemeWait is how long the window's start waits for the first answer, counted
	// from when the bus was asked, and schemeTimeout what the bus gets to give it.
	schemeWait    = 150 * time.Millisecond
	schemeTimeout = 2 * time.Second
	// hintPause is the least time from one read of the portal to the next: with hints
	// coming without end, ten reads a second.
	hintPause = 100 * time.Millisecond

	portalBusName   = "org.freedesktop.portal.Desktop"
	portalPath      = "/org/freedesktop/portal/desktop"
	portalSettings  = "org.freedesktop.portal.Settings"
	portalMember    = "SettingChanged"
	appearanceSpace = "org.freedesktop.appearance"
	colorSchemeKey  = "color-scheme"
)

// portalScheme is the scheme of the settings portal on the session bus: see the top of
// the file.
func portalScheme(ctx context.Context, report func(scheme)) {
	watchPortal(ctx, func(opts ...dbus.ConnOption) (*dbus.Conn, error) {
		address := sessionBusAddress(os.Getenv, isSocket)
		if address == "" {
			return nil, errors.New("no session bus")
		}
		return dbus.Dial(address, opts...)
	}, schemeTimeout, report)
}

// sessionBusAddress is the address of the session bus: the unix sockets of the
// environment's, or the socket systemd's user session keeps in the runtime folder, or ""
// for none. An address of any other transport is left out (see the rules), and nothing is
// run to find a bus or to start one.
func sessionBusAddress(getenv func(string) string, isSocket func(string) bool) string {
	var unix []string
	for address := range strings.SplitSeq(getenv("DBUS_SESSION_BUS_ADDRESS"), ";") {
		if strings.HasPrefix(address, "unix:") {
			unix = append(unix, address)
		}
	}
	if len(unix) > 0 {
		return strings.Join(unix, ";")
	}
	if dir := getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(dir) {
		if path := filepath.Join(dir, "bus"); isSocket(path) {
			return "unix:path=" + dbus.EscapeBusAddressValue(path)
		}
	}
	return ""
}

// isSocket reports whether path is a socket.
func isSocket(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

// hints is the watcher's signal handler: a hint that the appearance changed leaves a mark,
// and nothing else of any signal is kept. godbus calls it as it reads the connection, so
// it never waits.
type hints struct {
	mark chan struct{} // One slot: any number of hints not looked at yet are one
}

func newHints() *hints { return &hints{mark: make(chan struct{}, 1)} }

// DeliverSignal is dbus.SignalHandler's.
func (h *hints) DeliverSignal(_, _ string, sig *dbus.Signal) {
	if !appearanceHint(sig) {
		return
	}
	select {
	case h.mark <- struct{}{}:
	default:
	}
}

// watchPortal asks the settings portal of the bus dial connects to for the colour
// scheme, reports it, and then reports it whenever it has changed, until ctx ends or the
// bus goes away: see the rules. dial is given the connection's options. The bus gets
// answerIn for the handshake and the first answer together, and for each answer after.
func watchPortal(ctx context.Context, dial func(...dbus.ConnOption) (*dbus.Conn, error), answerIn time.Duration, report func(scheme)) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // Closes the connection, which is made with ctx, and ends a read under way
	first, stop := context.WithTimeout(ctx, answerIn)
	defer stop()
	hinted := newHints()
	conn, err := dial(dbus.WithContext(ctx), dbus.WithSignalHandler(hinted))
	if err != nil {
		return
	}
	defer conn.Close()
	// The handshake has no time limit of its own: closing the connection ends it.
	unblock := context.AfterFunc(first, func() {
		if errors.Is(first.Err(), context.DeadlineExceeded) {
			_ = conn.Close()
		}
	})
	defer unblock()
	if conn.Auth(nil) != nil || conn.Hello() != nil {
		return
	}
	// The hints first, so that no change falls between the reading and the listening.
	if conn.AddMatchSignalContext(first,
		dbus.WithMatchSender(portalBusName), dbus.WithMatchObjectPath(portalPath),
		dbus.WithMatchInterface(portalSettings), dbus.WithMatchMember(portalMember),
		dbus.WithMatchArg(0, appearanceSpace)) != nil {
		return
	}
	// read asks the portal, within within. method is the one this portal has.
	portal := conn.Object(portalBusName, portalPath)
	method := portalSettings + ".ReadOne"
	read := func(within context.Context) (scheme, bool) {
		var value dbus.Variant
		if portal.CallWithContext(within, method, 0, appearanceSpace, colorSchemeKey).Store(&value) != nil {
			return schemeNone, false
		}
		return schemeOf(value)
	}
	last, ok := read(first)
	if !ok {
		// A portal from before ReadOne: Read, which wraps the value once more.
		method = portalSettings + ".Read"
		if last, ok = read(first); !ok {
			return // No portal, or no scheme in it
		}
	}
	if !unblock() && first.Err() != nil {
		return // The answer came as the time ran out, and the connection is closing
	}
	report(last)

	// From here on the watcher only waits in this loop. A read is on a goroutine of its
	// own, one at a time: its answer has a slot waiting, so it never waits for a watcher
	// that has returned, and it ends with ctx, which the call is made under.
	type answer struct {
		now scheme
		ok  bool
	}
	answers := make(chan answer, 1)
	reading, again, pausing := false, false, false
	asked := time.Now() // When the last read began
	ask := func() {
		reading, asked = true, time.Now()
		go func() {
			within, done := context.WithTimeout(ctx, answerIn)
			defer done()
			now, ok := read(within)
			answers <- answer{now, ok}
		}()
	}
	pause := time.NewTimer(time.Hour) // Runs while a read is put off
	pause.Stop()
	defer pause.Stop()
	// want is a read wanted: at once, or when hintPause has passed since the last began.
	want := func() {
		if wait := hintPause - time.Since(asked); wait > 0 {
			pausing = true
			pause.Reset(wait)
			return
		}
		ask()
	}
	gone := conn.Context().Done() // Closed with the connection: ctx ended, or the bus went away
	for {
		select {
		case <-gone:
			return
		case <-hinted.mark:
			switch {
			case reading:
				again = true // The answer on its way may be older than this hint
			case !pausing: // Else the read to come is after it
				want()
			}
		case a := <-answers:
			reading = false
			select {
			case <-hinted.mark: // A hint not looked at yet came before this answer was
				again = true
			default:
			}
			if a.ok && a.now != last {
				last = a.now
				report(last)
			}
			if again {
				again = false
				want()
			}
		case <-pause.C:
			pausing = false
			ask()
		}
	}
}

// appearanceHint reports whether sig says a setting of the appearance changed: the
// portal's signal, at the portal's path, for that namespace. Who sent it is not asked:
// it is only a reason to read.
func appearanceHint(sig *dbus.Signal) bool {
	if sig == nil || sig.Path != portalPath || sig.Name != portalSettings+"."+portalMember || len(sig.Body) == 0 {
		return false
	}
	space, _ := sig.Body[0].(string)
	return space == appearanceSpace
}

// schemeOf reads the portal's value of color-scheme: a number, which Read wraps in one
// variant more than ReadOne. ok is false for anything else.
func schemeOf(v dbus.Variant) (s scheme, ok bool) {
	value := v.Value()
	for range 4 {
		inner, wrapped := value.(dbus.Variant)
		if !wrapped {
			break
		}
		value = inner.Value()
	}
	n, ok := value.(uint32)
	if !ok {
		return schemeNone, false
	}
	switch n {
	case 1:
		return schemeDark, true
	case 2:
		return schemeLight, true
	}
	return schemeNone, true // 0 is no preference, and so is a value from the future
}
