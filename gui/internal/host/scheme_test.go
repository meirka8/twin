package host

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// The session bus is a unix socket: the environment's, or the one of the runtime folder,
// and nothing else. An address of any other transport is never dialled (godbus would
// connect to a host on the network, or read a file and send it), and no program is run to
// find a bus.
func TestSessionBusAddress(t *testing.T) {
	sockets := map[string]bool{"/run/user/1000/bus": true, "/run/user/7/a,b/bus": true}
	isSocket := func(path string) bool { return sockets[path] }
	const run = "/run/user/1000"
	for _, tc := range []struct {
		name    string
		address string // $DBUS_SESSION_BUS_ADDRESS
		runtime string // $XDG_RUNTIME_DIR
		want    string
	}{
		{"the environment's", "unix:path=/tmp/bus", run, "unix:path=/tmp/bus"},
		{"an abstract socket", "unix:abstract=/tmp/dbus-E1c73yNqrG,guid=0123", run, "unix:abstract=/tmp/dbus-E1c73yNqrG,guid=0123"},
		{"the runtime folder's socket", "", run, "unix:path=/run/user/1000/bus"},
		{"a path is escaped", "", "/run/user/7/a,b", "unix:path=/run/user/7/a%2cb/bus"},
		{"no socket there", "", "/run/user/2000", ""},
		{"a relative runtime folder", "", "run/user/1000", ""},
		{"nothing", "", "", ""},
		// Not a unix socket: left out, and the runtime folder's is taken if it is there.
		{"autolaunch", "autolaunch:", run, "unix:path=/run/user/1000/bus"},
		{"autolaunch with a scope", "autolaunch:scope=x", run, "unix:path=/run/user/1000/bus"},
		{"tcp", "tcp:host=198.51.100.7,port=4242", run, "unix:path=/run/user/1000/bus"},
		{"tcp and no socket", "tcp:host=198.51.100.7,port=4242", "/run/user/2000", ""},
		{"nonce-tcp", "nonce-tcp:host=198.51.100.7,port=4242,noncefile=/home/user/.ssh/id_ed25519", "", ""},
		{"unixexec", "unixexec:path=/bin/sh,argv1=-c,argv2=true", "", ""},
		{"launchd", "launchd:env=DBUS_LAUNCHD_SESSION_BUS_SOCKET", "", ""},
		{"no transport", "/run/user/1000/bus", "", ""},
		{"a transport that only starts like it", "unixexec:path=/x;unixes:path=/y;UNIX:path=/z", "", ""},
		// A list: its unix sockets, in their order, and nothing else of it.
		{"a unix socket, then tcp", "unix:path=/a;tcp:host=198.51.100.7,port=4242", run, "unix:path=/a"},
		{"tcp, then a unix socket", "tcp:host=198.51.100.7,port=4242;unix:path=/a", run, "unix:path=/a"},
		{"two unix sockets around a nonce-tcp", "unix:path=/a;nonce-tcp:host=h,noncefile=/f;unix:abstract=b;", "", "unix:path=/a;unix:abstract=b"},
	} {
		env := map[string]string{"DBUS_SESSION_BUS_ADDRESS": tc.address, "XDG_RUNTIME_DIR": tc.runtime}
		got := sessionBusAddress(func(k string) string { return env[k] }, isSocket)
		if got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		for part := range strings.SplitSeq(got, ";") {
			if got != "" && !strings.HasPrefix(part, "unix:") {
				t.Errorf("%s: %q would be dialled", tc.name, part)
			}
		}
	}
}

// The portal's value is a number, wrapped once by ReadOne and twice by Read: 1 is dark, 2
// is light, and anything else a number can be is no preference. What is not a number is
// not a scheme.
func TestSchemeOf(t *testing.T) {
	for _, tc := range []struct {
		value any
		want  scheme
		ok    bool
	}{
		{uint32(0), schemeNone, true},
		{uint32(1), schemeDark, true},
		{uint32(2), schemeLight, true},
		{uint32(3), schemeNone, true},
		{dbus.MakeVariant(uint32(2)), schemeLight, true},
		{dbus.MakeVariant(dbus.MakeVariant(uint32(1))), schemeDark, true},
		{int32(2), schemeNone, false},
		{"prefer-dark", schemeNone, false},
		{[]uint32{2}, schemeNone, false},
	} {
		if got, ok := schemeOf(dbus.MakeVariant(tc.value)); got != tc.want || ok != tc.ok {
			t.Errorf("%#v: %v, %v, want %v, %v", tc.value, got, ok, tc.want, tc.ok)
		}
	}
}

// A signal is a hint to read the scheme again only when it is the portal's SettingChanged,
// at the portal's path, for the appearance: whatever its key and its value, which are not
// believed anyway.
func TestAppearanceHint(t *testing.T) {
	sig := func(path, name string, body ...any) *dbus.Signal {
		return &dbus.Signal{Sender: ":1.666", Path: dbus.ObjectPath(path), Name: name, Body: body}
	}
	const changed = portalSettings + ".SettingChanged"
	two := dbus.MakeVariant(uint32(2))
	for _, tc := range []struct {
		name string
		sig  *dbus.Signal
		want bool
	}{
		{"the colour scheme", sig(portalPath, changed, appearanceSpace, colorSchemeKey, two), true},
		{"another key of the appearance", sig(portalPath, changed, appearanceSpace, "contrast", dbus.MakeVariant(uint32(1))), true},
		{"a value that is no number", sig(portalPath, changed, appearanceSpace, colorSchemeKey, "dark"), true},
		{"the namespace alone", sig(portalPath, changed, appearanceSpace), true},
		{"another namespace", sig(portalPath, changed, "org.gnome.desktop.interface", colorSchemeKey, two), false},
		{"a namespace that only starts like it", sig(portalPath, changed, appearanceSpace+".more", colorSchemeKey, two), false},
		{"a namespace that is no text", sig(portalPath, changed, uint32(2), colorSchemeKey, two), false},
		{"no body", sig(portalPath, changed), false},
		{"another member", sig(portalPath, portalSettings+".SettingsChanged", appearanceSpace, colorSchemeKey, two), false},
		{"another interface", sig(portalPath, "org.example.Settings.SettingChanged", appearanceSpace, colorSchemeKey, two), false},
		{"another path", sig(portalPath+"/other", changed, appearanceSpace, colorSchemeKey, two), false},
		{"the root path", sig("/", changed, appearanceSpace, colorSchemeKey, two), false},
		{"no path", sig("", changed, appearanceSpace, colorSchemeKey, two), false},
		{"no signal", nil, false},
	} {
		if got := appearanceHint(tc.sig); got != tc.want {
			t.Errorf("%s: a hint: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// fakeBus is a session bus with a settings portal on it, played by the test over a pipe:
// the handshake, Hello, AddMatch, and the portal's Read and ReadOne as the fields say.
// No bus of the machine is talked to.
type fakeBus struct {
	t      *testing.T
	client net.Conn // The end the code under test dials
	server net.Conn

	value     any           // What color-scheme is
	noReadOne bool          // The portal has no ReadOne: an older one
	noPortal  bool          // Nothing has the portal's name
	silent    bool          // The portal never answers a read
	hold      chan struct{} // When set, the portal answers a read only once it is closed
	reads     int           // The reads the portal was asked for

	mu     sync.Mutex // Held to write to server
	serial uint32
	rules  []string // The match rules added
	calls  []string // The members called, in order
	ready  chan struct{}
	once   sync.Once
}

func newFakeBus(t *testing.T) *fakeBus {
	t.Helper()
	client, server := net.Pipe()
	b := &fakeBus{t: t, client: client, server: server, value: uint32(0), ready: make(chan struct{})}
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return b
}

// dial is the bus's dial: the client end of the pipe, with the options a dialled one gets.
func (b *fakeBus) dial(opts ...dbus.ConnOption) (*dbus.Conn, error) {
	return dbus.NewConn(b.client, opts...)
}

// set makes value what color-scheme is, without a word to anyone.
func (b *fakeBus) set(value any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.value = value
}

// asked is how many reads the portal was asked for so far.
func (b *fakeBus) asked() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reads
}

// serve answers the client until the pipe closes.
func (b *fakeBus) serve() {
	in := bufio.NewReader(b.server)
	if _, err := in.ReadByte(); err != nil { // The null byte a client starts with
		return
	}
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "AUTH":
			b.line("REJECTED EXTERNAL")
		case strings.HasPrefix(line, "AUTH EXTERNAL"):
			b.line("OK 0123456789abcdef0123456789abcdef")
		case line == "BEGIN":
			b.messages(in)
			return
		default:
			b.line("ERROR")
		}
	}
}

func (b *fakeBus) line(s string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, _ = b.server.Write([]byte(s + "\r\n"))
}

// messages answers the method calls of the client.
func (b *fakeBus) messages(in *bufio.Reader) {
	for {
		msg, err := dbus.DecodeMessage(in)
		if err != nil {
			return
		}
		if msg.Type != dbus.TypeMethodCall {
			continue
		}
		member, _ := msg.Headers[dbus.FieldMember].Value().(string)
		dest, _ := msg.Headers[dbus.FieldDestination].Value().(string)
		b.mu.Lock()
		b.calls = append(b.calls, member)
		reading := dest == portalBusName && (member == "ReadOne" || member == "Read")
		if reading {
			b.reads++
		}
		// The value as the read arrives is its answer, whenever that is sent: a portal
		// need not answer in the order of its signals, and a change made while the answer
		// is held is not in it.
		value := dbus.MakeVariant(b.value)
		hold, noReadOne, noPortal, silent := b.hold, b.noReadOne, b.noPortal, b.silent
		b.mu.Unlock()
		if reading && hold != nil {
			<-hold
		}
		switch {
		case member == "Hello":
			b.reply(msg, ":1.42")
		case member == "AddMatch":
			rule, _ := msg.Body[0].(string)
			b.mu.Lock()
			b.rules = append(b.rules, rule)
			b.mu.Unlock()
			b.reply(msg)
		case dest == portalBusName && noPortal:
			b.fail(msg, "org.freedesktop.DBus.Error.ServiceUnknown")
		case dest == portalBusName && silent:
			b.once.Do(func() { close(b.ready) }) // Asked, and not answered
		case dest == portalBusName && (member == "ReadOne" && !noReadOne || member == "Read"):
			if member == "Read" {
				value = dbus.MakeVariant(value)
			}
			b.reply(msg, value)
			b.once.Do(func() { close(b.ready) })
		default:
			b.fail(msg, "org.freedesktop.DBus.Error.UnknownMethod")
		}
	}
}

// send writes msg to the client, with a serial of its own.
func (b *fakeBus) send(msg *dbus.Message) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var buf bytes.Buffer
	if err := msg.EncodeTo(&buf, binary.LittleEndian); err != nil {
		b.t.Errorf("the fake bus could not encode %v: %v", msg, err)
		return
	}
	b.serial++
	binary.LittleEndian.PutUint32(buf.Bytes()[8:12], b.serial) // The serial, which a Message does not let one set
	_, _ = b.server.Write(buf.Bytes())
}

func (b *fakeBus) reply(to *dbus.Message, body ...any) {
	msg := &dbus.Message{Type: dbus.TypeMethodReply, Flags: dbus.FlagNoReplyExpected, Body: body,
		Headers: map[dbus.HeaderField]dbus.Variant{dbus.FieldReplySerial: dbus.MakeVariant(to.Serial())}}
	if len(body) > 0 {
		msg.Headers[dbus.FieldSignature] = dbus.MakeVariant(dbus.SignatureOf(body...))
	}
	b.send(msg)
}

func (b *fakeBus) fail(to *dbus.Message, name string) {
	b.send(&dbus.Message{Type: dbus.TypeError, Flags: dbus.FlagNoReplyExpected, Headers: map[dbus.HeaderField]dbus.Variant{
		dbus.FieldReplySerial: dbus.MakeVariant(to.Serial()), dbus.FieldErrorName: dbus.MakeVariant(name)}})
}

// changed is the portal's SettingChanged for a setting, as the portal sends it. It says
// what it says: the portal's own value is b.value.
func (b *fakeBus) changed(space, key string, value any) {
	b.signal(portalPath, "SettingChanged", space, key, value)
}

// signal is a signal of the settings interface sent to the client, from anyone: the
// sender is not the portal's, and the path and the member are what the caller says.
func (b *fakeBus) signal(path, member, space, key string, value any) {
	body := []any{space, key, dbus.MakeVariant(value)}
	b.send(&dbus.Message{Type: dbus.TypeSignal, Flags: dbus.FlagNoReplyExpected, Body: body, Headers: map[dbus.HeaderField]dbus.Variant{
		dbus.FieldPath:      dbus.MakeVariant(dbus.ObjectPath(path)),
		dbus.FieldInterface: dbus.MakeVariant(portalSettings),
		dbus.FieldMember:    dbus.MakeVariant(member),
		dbus.FieldSender:    dbus.MakeVariant(":1.666"),
		dbus.FieldSignature: dbus.MakeVariant(dbus.SignatureOf(body...)),
	}})
}

// called are the members called so far.
func (b *fakeBus) called() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.calls)
}

// schemeLog keeps what a source reports, in order.
type schemeLog struct {
	ch chan scheme
}

func newSchemeLog() *schemeLog { return &schemeLog{ch: make(chan scheme, 64)} }

func (l *schemeLog) report(s scheme) { l.ch <- s }

// next is the next scheme reported; the test fails if none comes.
func (l *schemeLog) next(t *testing.T) scheme {
	t.Helper()
	select {
	case s := <-l.ch:
		return s
	case <-time.After(20 * time.Second):
		t.Fatal("no scheme was reported")
		return schemeNone
	}
}

// none fails the test if a scheme was reported.
func (l *schemeLog) none(t *testing.T, when string) {
	t.Helper()
	select {
	case s := <-l.ch:
		t.Errorf("%s: scheme %v was reported", when, s)
	default:
	}
}

// watch runs watchPortal on b and returns the channel closed when it returned.
func (b *fakeBus) watch(ctx context.Context, answerIn time.Duration, log *schemeLog) <-chan struct{} {
	go b.serve()
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchPortal(ctx, b.dial, answerIn, log.report)
	}()
	return done
}

// ended fails the test unless done is closed in time.
func ended(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("%s: the watch did not end", what)
	}
}

// The portal is asked for the scheme and then listened to: the first value is reported,
// then the scheme whenever the portal says a setting of the appearance changed and its
// answer is another one, until the context ends.
func TestPortalScheme(t *testing.T) {
	b := newFakeBus(t)
	b.value = uint32(1)
	log := newSchemeLog()
	ctx, cancel := context.WithCancel(context.Background())
	done := b.watch(ctx, time.Minute, log)
	if got := log.next(t); got != schemeDark {
		t.Fatalf("the first scheme is %v, want dark", got)
	}
	// The changes were asked for before the value, of the portal's settings only.
	if got := b.called(); !slices.Equal(got, []string{"Hello", "AddMatch", "ReadOne"}) {
		t.Errorf("the bus was called %v", got)
	}
	b.mu.Lock()
	rules := slices.Clone(b.rules)
	b.mu.Unlock()
	if len(rules) != 1 {
		t.Fatalf("match rules %q", rules)
	}
	for _, part := range []string{"type='signal'", "sender='" + portalBusName + "'", "path='" + portalPath + "'",
		"interface='" + portalSettings + "'", "member='SettingChanged'", "arg0='" + appearanceSpace + "'"} {
		if !strings.Contains(rules[0], part) {
			t.Errorf("the match rule %q lacks %s", rules[0], part)
		}
	}
	// change is the portal's setting changing, with its signal, and the scheme reported.
	change := func(value uint32, want scheme) {
		t.Helper()
		b.set(value)
		b.changed(appearanceSpace, colorSchemeKey, value)
		if got := log.next(t); got != want {
			t.Errorf("after a change to %d: %v, want %v", value, got, want)
		}
	}
	change(2, schemeLight)
	change(0, schemeNone)
	change(1, schemeDark)
	change(2, schemeLight)
	reads := b.asked()

	// What is not the portal's signal for the appearance asks for nothing: another
	// namespace, another member, another path.
	b.changed("org.gnome.desktop.interface", colorSchemeKey, uint32(1))
	b.signal(portalPath, "SettingsChanged", appearanceSpace, colorSchemeKey, uint32(1))
	b.signal("/org/freedesktop/portal/desktop/other", "SettingChanged", appearanceSpace, colorSchemeKey, uint32(1))
	b.signal("/", "SettingChanged", appearanceSpace, colorSchemeKey, uint32(1))
	// A signal anyone sent, at the right path, says dark: the portal is asked, and its
	// answer is light still. So with a signal that is no number, and with another setting
	// of the appearance: contrast is a number too, and 1 is not dark.
	b.changed(appearanceSpace, colorSchemeKey, uint32(1))
	b.changed(appearanceSpace, colorSchemeKey, "dark")
	b.changed(appearanceSpace, "contrast", uint32(1))
	b.changed(appearanceSpace, "accent-color", []float64{1, 0, 0})
	// The next real change is the next thing reported, and it is not to dark: none of
	// those was believed.
	change(0, schemeNone)
	if asked := b.asked() - reads; asked < 1 || asked > 5 {
		t.Errorf("the portal was asked %d times for four hints and a change; the others are no hint at all", asked)
	}
	// A forged signal is believed when, and only when, the portal's answer changed.
	b.set(uint32(2))
	b.signal(portalPath, "SettingChanged", appearanceSpace, "contrast", uint32(0))
	if got := log.next(t); got != schemeLight {
		t.Errorf("after the portal's value changed and a hint: %v", got)
	}
	cancel()
	ended(t, done, "the context ended")
	log.none(t, "after the end")
}

// settled is f's value once it has stopped changing for a while.
func settled(t *testing.T, f func() int) int {
	t.Helper()
	last, since, deadline := f(), time.Now(), time.Now().Add(time.Minute)
	for time.Since(since) < 5*hintPause {
		if time.Now().After(deadline) {
			t.Fatal("the count did not settle in a minute")
		}
		time.Sleep(10 * time.Millisecond)
		if now := f(); now != last {
			last, since = now, time.Now()
		}
	}
	return last
}

// noWatcher fails the test unless every goroutine of watchPortal has ended: the watcher
// itself and a read it left under way.
func noWatcher(t *testing.T) {
	t.Helper()
	eventually(t, "the watcher's goroutines ending", func() bool {
		buf := make([]byte, 1<<20)
		return !strings.Contains(string(buf[:runtime.Stack(buf, true)]), "host.watchPortal")
	})
}

// A flood of signals is a few reads, one at a time and no two within hintPause, and what
// is reported is the portal's answer, not what the signals say or the order they come in:
// four thousand of them, alternating dark and light and ending on dark, while the portal
// says light.
func TestPortalSchemeFlood(t *testing.T) {
	b := newFakeBus(t)
	b.value = uint32(1)
	log := newSchemeLog()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := b.watch(ctx, time.Minute, log)
	if got := log.next(t); got != schemeDark {
		t.Fatalf("the first scheme is %v, want dark", got)
	}
	before, start := b.asked(), time.Now()
	b.set(uint32(2))
	const signals = 4000
	for i := range signals {
		b.changed(appearanceSpace, colorSchemeKey, uint32(2-i%2)) // Light, dark, …, dark
	}
	if got := log.next(t); got != schemeLight {
		t.Fatalf("after the flood: %v, want the portal's light", got)
	}
	// Once the reads have stopped: at least one, and no more than the time allows, with
	// one for the first hint and one more for a read begun as the count was taken.
	reads := settled(t, b.asked) - before
	if most := 2 + int(time.Since(start)/hintPause); reads < 1 || reads > most {
		t.Errorf("the portal was asked %d times for %d signals in %v; at most %d, one every %v", reads, signals, time.Since(start), most, hintPause)
	}
	log.none(t, "after the flood")
	// The watcher is still listening.
	b.set(uint32(1))
	b.changed(appearanceSpace, colorSchemeKey, uint32(1))
	if got := log.next(t); got != schemeDark {
		t.Errorf("after the flood and a change: %v, want dark", got)
	}
	cancel()
	ended(t, done, "the context ended")
	log.none(t, "after the end")
	noWatcher(t)
}

// A portal may answer a read with the value of before a change whose signal it has sent
// already: a hint starts a read, the scheme changes and says so, and only then is the
// read answered, with the old value. The change is reported all the same: a hint that
// came during a read is read again.
func TestPortalSchemeStaleAnswer(t *testing.T) {
	b := newFakeBus(t)
	b.value = uint32(1)
	log := newSchemeLog()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := b.watch(ctx, time.Minute, log)
	if got := log.next(t); got != schemeDark {
		t.Fatalf("the first scheme is %v, want dark", got)
	}
	hold := make(chan struct{})
	b.mu.Lock()
	b.hold = hold
	b.mu.Unlock()
	before := b.asked()
	b.changed(appearanceSpace, "contrast", uint32(1)) // A hint, with the scheme as it was
	eventually(t, "the read for the hint", func() bool { return b.asked() == before+1 })
	// The read is with the portal, which will answer dark. The scheme turns light, and
	// its signal goes out first.
	b.mu.Lock()
	b.value, b.hold = uint32(2), nil
	b.mu.Unlock()
	b.changed(appearanceSpace, colorSchemeKey, uint32(2))
	close(hold)
	if got := log.next(t); got != schemeLight {
		t.Errorf("after a change during a read: %v, want light", got)
	}
	if reads := settled(t, b.asked) - before; reads != 2 {
		t.Errorf("the portal was asked %d times, want 2: for the hint, and again for the one that came meanwhile", reads)
	}
	cancel()
	ended(t, done, "the context ended")
	log.none(t, "after the end")
	noWatcher(t)
}

// A portal that stops answering and a flood of hints: one read is under way and no other
// is begun, nothing of the hints is kept, and the watcher ends with its context at once,
// not when the read gives up, a minute later.
func TestPortalSchemeSilentPortalFlood(t *testing.T) {
	b := newFakeBus(t)
	b.value = uint32(1)
	log := newSchemeLog()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := b.watch(ctx, time.Minute, log)
	if got := log.next(t); got != schemeDark {
		t.Fatalf("the first scheme is %v, want dark", got)
	}
	b.mu.Lock()
	b.silent = true
	b.mu.Unlock()
	before := b.asked()
	for range 4000 {
		b.changed(appearanceSpace, colorSchemeKey, uint32(2))
	}
	if reads := settled(t, b.asked) - before; reads != 1 {
		t.Errorf("the portal was asked %d times while it answered nothing, want once", reads)
	}
	cancel()
	ended(t, done, "the context ended with a read under way")
	log.none(t, "from a portal that answers nothing")
	noWatcher(t)
}

// The connection's signal handler keeps nothing of the signals: any number of hints are
// one mark, and it never waits for the watcher to take it.
func TestHintsKeepNothing(t *testing.T) {
	hint := &dbus.Signal{Path: portalPath, Name: portalSettings + ".SettingChanged", Body: []any{appearanceSpace, colorSchemeKey, dbus.MakeVariant(uint32(2))}}
	other := &dbus.Signal{Path: portalPath, Name: portalSettings + ".SettingChanged", Body: []any{"org.gnome.desktop.interface", colorSchemeKey, dbus.MakeVariant(uint32(2))}}
	h := newHints()
	for range 1000 {
		h.DeliverSignal(portalSettings, "SettingChanged", other)
		h.DeliverSignal(portalSettings, "SettingChanged", nil)
	}
	if len(h.mark) != 0 {
		t.Errorf("signals that are no hint left %d marks", len(h.mark))
	}
	for range 300000 {
		h.DeliverSignal(portalSettings, "SettingChanged", hint)
	}
	if len(h.mark) != 1 || cap(h.mark) != 1 {
		t.Errorf("300,000 hints left %d marks in room for %d, want 1 in 1", len(h.mark), cap(h.mark))
	}
	<-h.mark
	h.DeliverSignal(portalSettings, "SettingChanged", hint)
	if len(h.mark) != 1 {
		t.Errorf("a hint after the mark was taken left %d marks", len(h.mark))
	}
}

// A portal from before ReadOne is asked with Read, whose value is wrapped once more.
func TestPortalSchemeOldPortal(t *testing.T) {
	b := newFakeBus(t)
	b.value, b.noReadOne = uint32(2), true
	log := newSchemeLog()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := b.watch(ctx, time.Minute, log)
	if got := log.next(t); got != schemeLight {
		t.Errorf("the scheme is %v, want light", got)
	}
	if got := b.called(); !slices.Equal(got, []string{"Hello", "AddMatch", "ReadOne", "Read"}) {
		t.Errorf("the bus was called %v", got)
	}
	_ = b.server.Close() // The bus goes away
	ended(t, done, "the bus went away")
}

// No portal, a setting that is no number, no bus at all and a bus that never answers: no
// scheme is reported, and the watch ends by itself. The silent bus is given up after its
// time, however long the window lives.
func TestPortalSchemeNothingToLearn(t *testing.T) {
	t.Run("no portal", func(t *testing.T) {
		b := newFakeBus(t)
		b.noPortal = true
		log := newSchemeLog()
		ended(t, b.watch(context.Background(), time.Minute, log), "no portal")
		log.none(t, "with no portal")
	})
	t.Run("not a number", func(t *testing.T) {
		b := newFakeBus(t)
		b.value = "prefer-dark"
		log := newSchemeLog()
		ended(t, b.watch(context.Background(), time.Minute, log), "a value that is no number")
		log.none(t, "with a value that is no number")
	})
	t.Run("no bus", func(t *testing.T) {
		log := newSchemeLog()
		done := make(chan struct{})
		go func() {
			defer close(done)
			watchPortal(context.Background(), func(...dbus.ConnOption) (*dbus.Conn, error) { return nil, errors.New("no bus") }, time.Minute, log.report)
		}()
		ended(t, done, "no bus")
		log.none(t, "with no bus")
	})
	t.Run("a portal that never answers", func(t *testing.T) {
		b := newFakeBus(t)
		b.silent = true
		log := newSchemeLog()
		done := b.watch(context.Background(), 50*time.Millisecond, log)
		select {
		case <-b.ready: // It was asked: the time runs out while it says nothing
		case <-done: // Or ran out before it was, on a slow machine: the end is the same
		}
		ended(t, done, "a silent portal")
		log.none(t, "with a silent portal")
	})
	t.Run("a bus that never answers", func(t *testing.T) {
		client, server := net.Pipe()
		defer func() { _ = server.Close() }()
		go func() { // Reads what the client says, and says nothing
			buf := make([]byte, 256)
			for {
				if _, err := server.Read(buf); err != nil {
					return
				}
			}
		}()
		log := newSchemeLog()
		done := make(chan struct{})
		go func() {
			defer close(done)
			watchPortal(context.Background(), func(opts ...dbus.ConnOption) (*dbus.Conn, error) { return dbus.NewConn(client, opts...) },
				50*time.Millisecond, log.report)
		}()
		ended(t, done, "a silent bus")
		log.none(t, "with a silent bus")
	})
}
