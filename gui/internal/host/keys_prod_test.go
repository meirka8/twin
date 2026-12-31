//go:build prod

package host

import (
	"slices"
	"testing"

	"github.com/go-gui-org/go-gui/gui"

	"github.com/meirka8/twin/internal/twin"
)

// inspectorTakesF12: not in this build.
const inspectorTakesF12 = false

// In the build twin-gui ships as (-tags prod), go-gui has no inspector, and F12 is a key
// like F1 to F11: forwarded to Twin and consumed. Without the tag go-gui takes it first
// (Window.inspectorKeyHook) and opens its inspector over the grid, so this test is of the
// tagged build only.
func TestF12ReachesTwin(t *testing.T) {
	s := newFakeSession(twin.Frame{})
	a := fakeApp(t, s, 800, 600)
	a.win.TestRender(nil)
	e := &gui.Event{Type: gui.EventKeyDown, KeyCode: gui.KeyF12}
	a.win.EventFn(e)
	a.win.TestRender(nil)
	if got := s.keys(); !slices.Equal(got, []string{"f12"}) || !e.IsHandled {
		t.Errorf("keys sent %q, consumed %v; want f12, consumed", got, e.IsHandled)
	}
	if !slices.Contains(twin.KeyNames(), "f12") {
		t.Error("f12 is not a key name of Twin's")
	}
	if found := a.win.TestFindings(gui.DebugAll); len(found) > 0 {
		t.Errorf("go-gui's checks of the window: %v", found)
	}
}
