//go:build !prod

package host

// inspectorTakesF12: without the prod tag go-gui takes F12 for its inspector before any
// handler sees it (Window.inspectorKeyHook), so a test of this build sends none through a
// window.
const inspectorTakesF12 = true
