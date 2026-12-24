package twin

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// clickAt is a left click at cell (x, y); mod holds Ctrl or Shift.
func clickAt(x, y int, mod tea.KeyMod) tea.MouseClickMsg {
	return tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft, Mod: mod}
}

// wheelAt is a notch of the wheel at cell (x, y), down or up.
func wheelAt(x, y int, down bool) tea.MouseWheelMsg {
	b := tea.MouseWheelUp
	if down {
		b = tea.MouseWheelDown
	}
	return tea.MouseWheelMsg{X: x, Y: y, Button: b}
}

// fixedClock makes m's clock read *now, which the test moves on.
func fixedClock(m model, now *time.Time) model {
	m.keyClock = func() time.Time { return *now }
	return m
}

// rowCell is the cell of the screen where the pane on side s draws the first character
// of its entry i, as View lays the pane out: one column in Full mode, columns of rows in
// Brief mode, under the filter line if there is one.
func rowCell(m model, s, i int) (x, y int) {
	p := m.sidePane(s)
	r := i - p.viewportY
	col := 0
	if p.mode == listingBrief {
		col, r = r/p.listRows(), r%p.listRows()
	}
	y = 1 + r
	if p.filterShown() {
		y++
	}
	return m.paneLeft(s) + 1 + col*(p.briefCellWidth()+1) + 1, y
}

// screenLines is the plain text of m's screen, a line per row.
func screenLines(m model) []string {
	return strings.Split(strings.TrimSuffix(frame(m), "\n"), "\n")
}

// cellText is the text of line from cell x, width cells wide.
func cellText(line string, x, width int) string { return ansi.Cut(line, x, x+width) }

// cellOf is the cell where sub starts in line, -1 if it is not there.
func cellOf(line, sub string) int {
	i := strings.Index(line, sub)
	if i < 0 {
		return -1
	}
	return ansi.StringWidth(line[:i])
}

// checkHits checks hitTest against the screen drawn: each entry shown is hit where its name
// is drawn, each key of the key bar where its number is, the status bar on its line, and no
// cell off the screen is anything.
func checkHits(t *testing.T, m model) {
	t.Helper()
	lines := screenLines(m)
	for s := range 2 {
		p := m.sidePane(s)
		if m.panelOn() && p == m.inactivePane() {
			continue
		}
		for i := p.viewportY; i < len(p.files) && i < p.viewportY+p.pageSize(); i++ {
			x, y := rowCell(m, s, i)
			if x >= m.width || y >= len(lines) || p.width < 8 { // Narrower, a name is cut to "…"
				continue
			}
			first := string([]rune(p.files[i].shownName())[0]) // A result: its path below the folder searched
			if want := cellText(lines[y], x, ansi.StringWidth(first)); want != first {
				t.Errorf("%dx%d side %d: entry %d (%s) is not drawn at %d,%d: %q", m.width, m.height, s, i, p.files[i].Name, x, y, lines[y])
				continue
			}
			if h := m.hitTest(x, y); h.kind != hitRow || h.side != s || h.index != i {
				t.Errorf("%dx%d: cell %d,%d shows %s of side %d, hit %+v", m.width, m.height, x, y, p.files[i].Name, s, h)
			}
		}
	}
	b := m.bars()
	if b.keys > 0 {
		y := len(lines) - 1
		for i, h := range m.keyBarHints() {
			if got := cellText(lines[y], h.x, len(h.number)); got != h.number {
				t.Errorf("%dx%d: F%s is drawn at %q, not at cell %d", m.width, m.height, h.number, lines[y], h.x)
			}
			for x := h.x; x < h.x+h.width; x++ {
				if got := m.hitTest(x, y); got.kind != hitKey || got.index != i {
					t.Errorf("%dx%d: cell %d of the key bar hits %+v, not F%s", m.width, m.height, x, got, h.number)
				}
			}
		}
	}
	if b.status {
		_, boxH := m.leftPane.boxSize()
		if h := m.hitTest(0, boxH+b.strip); h.kind != hitStatus {
			t.Errorf("%dx%d: the status bar hits %+v", m.width, m.height, h)
		}
	}
	for _, c := range [][2]int{{-1, 0}, {0, -1}, {m.width, 0}, {0, m.height}} {
		if h := m.hitTest(c[0], c[1]); h.kind != hitNone {
			t.Errorf("%dx%d: %v off the screen hits %+v", m.width, m.height, c, h)
		}
	}
	for y := range m.height { // Nothing panics, at any cell
		for x := range m.width {
			m.hitTest(x, y)
		}
	}
}

// The hit test agrees with the screen at every size, in Full and Brief mode, with tabs,
// with a filter and with the quick view.
func TestHitTestMatchesTheScreen(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 30}, {40, 12}, {20, 5}, {10, 3}, {1, 1}} {
		t.Run(fmt.Sprintf("%dx%d", size[0], size[1]), func(t *testing.T) {
			m := goldenModel(t, size[0], size[1], fixtureColumns(), "/home/user/mix", "/home/user/other")
			checkHits(t, m)
			m = send(t, m, alt('t')) // Brief
			checkHits(t, m)
			m = send(t, m, newTabKey)
			checkHits(t, m)
			m = send(t, m, alt('t')) // Full, with two tabs
			m.leftPane.filter.SetValue("a")
			m.leftPane.arrange()
			checkHits(t, m)
			m = send(t, m, ctrlQ)
			checkHits(t, m)
			if size[1] >= 5 && size[0] >= 20 {
				_, boxH := m.leftPane.boxSize()
				if h := m.hitTest(m.width-2, boxH/2); h.kind != hitPanel {
					t.Errorf("the quick view hits %+v", h)
				}
			}
		})
	}
}

// The header's parts: the tabs' numbers, the folders of the path and the order mark.
func TestHitTestHeader(t *testing.T) {
	m := goldenModel(t, 120, 30, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, m, newTabKey)
	m = send(t, m, ctrlF(6)) // By size: the mark shows
	top := screenLines(m)[0]
	two := cellOf(top, "2 ")
	if two < 0 {
		t.Fatalf("no tab 2 in %q", top)
	}
	if h := m.hitTest(two, 0); h.kind != hitHeader || h.part != headerTab || h.tab != 1 || h.side != sideLeft {
		t.Errorf("tab 2 hits %+v", h)
	}
	path := cellOf(top, "/home/user/projects")
	for _, c := range []struct {
		at     int
		levels int
	}{{0, 3}, {1, 2}, {5, 2}, {6, 1}, {11, 0}, {len("/home/user/projects") - 1, 0}} {
		if h := m.hitTest(path+c.at, 0); h.kind != hitHeader || h.part != headerPath || h.levels != c.levels {
			t.Errorf("cell %d of the path hits %+v, want %d levels up", c.at, h, c.levels)
		}
	}
	mark := cellOf(top, "size")
	if h := m.hitTest(mark, 0); h.kind != hitHeader || h.part != headerSort {
		t.Errorf("the order mark (%q) hits %+v", top, h)
	}
	if h := m.hitTest(m.leftPane.width, 0); h.kind != hitPane { // The line of the border
		t.Errorf("the border hits %+v", h)
	}
}

// A click on an entry of the other pane makes it the active one, with the cursor there; it
// ends the quick search of the pane it leaves.
func TestClickMovesTheCursor(t *testing.T) {
	m := fixtureModel(t)
	m = typeText(t, m, "no")
	if m.leftPane.search.Value() == "" {
		t.Fatal("no quick search")
	}
	x, y := rowCell(m, sideRight, 2)
	m = send(t, m, clickAt(x, y, 0))
	if !m.rightPane.active || m.leftPane.active || m.rightPane.cursor != 2 {
		t.Fatalf("after the click: right active %v, cursor %d", m.rightPane.active, m.rightPane.cursor)
	}
	if m.leftPane.search.Value() != "" {
		t.Error("the quick search outlived the click")
	}
	x, y = rowCell(m, sideLeft, 4)
	m = send(t, m, clickAt(x, y, 0))
	if !m.leftPane.active || cursorName(t, m.leftPane) != m.leftPane.files[4].Name {
		t.Errorf("back on the left: active %v, cursor %d", m.leftPane.active, m.leftPane.cursor)
	}
	_, boxH := m.leftPane.boxSize()
	m = send(t, m, clickAt(m.width-3, boxH-3, 0)) // Below the right pane's entries
	if !m.rightPane.active || m.rightPane.cursor != 2 {
		t.Errorf("a click under the entries: right active %v, cursor %d", m.rightPane.active, m.rightPane.cursor)
	}
}

// Ctrl+click and a right click select or deselect the entry, and the cursor stays on it;
// Shift+click selects from the cursor to the entry. ".." is never selected.
func TestClickSelects(t *testing.T) {
	m := fixtureModel(t)
	x, y := rowCell(m, sideLeft, 5)
	m = send(t, m, clickAt(x, y, tea.ModCtrl))
	if _, ok := m.leftPane.selected[m.leftPane.files[5].Path]; !ok || m.leftPane.cursor != 5 {
		t.Fatalf("Ctrl+click: selected %v, cursor %d", m.leftPane.selected, m.leftPane.cursor)
	}
	m = send(t, m, tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseRight})
	if len(m.leftPane.selected) != 0 || m.leftPane.cursor != 5 {
		t.Fatalf("right click: selected %v, cursor %d", m.leftPane.selected, m.leftPane.cursor)
	}
	x, y = rowCell(m, sideLeft, 0)
	m = send(t, m, clickAt(x, y, tea.ModShift)) // From 5 up to ".."
	if len(m.leftPane.selected) != 5 || m.leftPane.cursor != 0 {
		t.Errorf("Shift+click: %d selected, cursor %d; want 5 and 0", len(m.leftPane.selected), m.leftPane.cursor)
	}
	for _, f := range m.leftPane.files[1:6] {
		if _, ok := m.leftPane.selected[f.Path]; !ok {
			t.Errorf("%s not selected", f.Name)
		}
	}
}

// A double click is Enter on the entry: a folder opens. Two clicks too far apart in time, or
// on two cells, are two clicks.
func TestDoubleClickEnters(t *testing.T) {
	now := goldenNow()
	m := fixedClock(fixtureModel(t), &now)
	m = cursorTo(t, m, "docs")
	i := m.leftPane.cursor
	x, y := rowCell(m, sideLeft, i)
	m = send(t, m, clickAt(x, y, 0))
	now = now.Add(doubleClick + time.Millisecond)
	m = send(t, m, clickAt(x, y, 0))
	if m.leftPane.path != "/home/user/projects" {
		t.Fatal("two slow clicks opened the folder")
	}
	m = send(t, m, clickAt(x+1, y, 0))
	if m.leftPane.path != "/home/user/projects" {
		t.Fatal("clicks on two cells opened the folder")
	}
	now = now.Add(100 * time.Millisecond)
	m = send(t, m, clickAt(x+1, y, 0))
	if m.leftPane.path != "/home/user/projects/docs" {
		t.Fatalf("a double click left the pane in %s", m.leftPane.path)
	}
	// A third click is a click again, not a second double click.
	m = send(t, m, clickAt(x+1, y, 0))
	if m.leftPane.path != "/home/user/projects/docs" {
		t.Errorf("a third click went on to %s", m.leftPane.path)
	}
}

// A press the window's host says became a drag attempt is no first click of a double click
// that acts: on an entry the click after it is a click of its own, and the one after that
// its double click; in a list the same; and off an entry the second click is still ignored,
// so a key of the key bar never runs twice for it.
func TestClickAfterADragAttempt(t *testing.T) {
	tried := func(m model) model {
		t.Helper()
		if cmd := (dragTriedMsg{}).apply(&m); cmd != nil {
			t.Fatal("marking the press ran a command")
		}
		return m
	}
	now := goldenNow()
	m := fixedClock(fixtureModel(t), &now)
	m = cursorTo(t, m, "docs")
	x, y := rowCell(m, sideLeft, m.leftPane.cursor)
	m = tried(send(t, m, clickAt(x, y, 0)))
	m = send(t, m, clickAt(x, y, 0))
	if m.leftPane.path != "/home/user/projects" {
		t.Fatalf("a click after a drag attempt opened the folder: %s", m.leftPane.path)
	}
	if f, _ := m.leftPane.cursorFile(); f.Name != "docs" || !m.leftPane.active {
		t.Errorf("that click left the cursor on %q", f.Name)
	}
	m = send(t, m, clickAt(x, y, 0))
	if m.leftPane.path != "/home/user/projects/docs" {
		t.Fatalf("the double click after it left the pane in %s", m.leftPane.path)
	}

	// The key bar: once, as for any two clicks, and a third click starts again.
	m = fixedClock(fixtureModel(t), &now)
	runs := 0
	m.setActions(append(defaultActions(), action{name: "count", title: "Count", keys: []string{"f2"}, run: func(*model) tea.Cmd { runs++; return nil }}))
	x, y = keyCell(t, m, "2")
	m = tried(send(t, m, clickAt(x, y, 0)))
	m = send(t, m, clickAt(x, y, 0))
	if runs != 1 {
		t.Errorf("a click on a key and one after a drag attempt from it ran it %d times", runs)
	}
	m = send(t, m, clickAt(x, y, 0))
	if runs != 2 {
		t.Errorf("a third click: %d runs", runs)
	}
	_ = m

	// A list: the entry is not run by the click after the attempt, and is by the next.
	mm, _, calls := menuModel(t, menuEntry{Title: "plain one", Command: "echo %f"})
	mm = fixedClock(mm, &now)
	mm = send(t, mm, menuKey)
	x, y = lineWith(t, mm, "plain one")
	mm = tried(send(t, mm, clickAt(x, y, 0)))
	mm = send(t, mm, clickAt(x, y, 0))
	if _, open := top(mm).(menuModal); !open || len(*calls) != 0 {
		t.Fatalf("a click after a drag attempt in the menu: top %T, ran %v", top(mm), *calls)
	}
	mm = send(t, mm, clickAt(x, y, 0))
	if top(mm) != nil || len(*calls) != 1 {
		t.Errorf("the double click after it: top %T, ran %v", top(mm), *calls)
	}

	// Nothing to mark: no click, or one a key press forgot.
	m = tried(fixedClock(fixtureModel(t), &now))
	if m.lastClick.tried || !m.lastClick.at.IsZero() {
		t.Errorf("with no click the memo is %+v", m.lastClick)
	}
}

// A double click on a key of the key bar runs it once: the second click is ignored.
func TestDoubleClickOnAKeyRunsItOnce(t *testing.T) {
	now := goldenNow()
	m := fixedClock(fixtureModel(t), &now)
	runs := 0
	m.setActions(append(defaultActions(), action{name: "count", title: "Count", keys: []string{"f2"}, run: func(*model) tea.Cmd { runs++; return nil }}))
	x, y := keyCell(t, m, "2")
	m = send(t, m, clickAt(x, y, 0))
	m = send(t, m, clickAt(x, y, 0))
	if runs != 1 {
		t.Errorf("a double click ran the key %d times", runs)
	}
	now = now.Add(time.Second)
	send(t, m, clickAt(x, y, 0))
	if runs != 2 {
		t.Errorf("a click a second later: %d runs", runs)
	}
}

// keyCell is the cell of the key bar where F-key number is.
func keyCell(t *testing.T, m model, number string) (x, y int) {
	t.Helper()
	for _, h := range m.keyBarHints() {
		if h.number == number {
			return h.x, m.height - 1
		}
	}
	t.Fatalf("F%s is not in the key bar", number)
	return 0, 0
}

// A click on a key of the key bar runs its action, through the same path as the key: not
// while it is disabled.
func TestClickOnTheKeyBar(t *testing.T) {
	m := fixtureModel(t)
	m = cursorTo(t, m, "..") // View needs a file or a folder, not ".."
	x, y := keyCell(t, m, "3")
	m = send(t, m, clickAt(x, y, 0))
	if top(m) != nil {
		t.Fatalf("a disabled View opened %T", top(m))
	}
	m = cursorTo(t, m, "notes.txt")
	m = send(t, m, clickAt(x+1, y, 0))
	if _, ok := top(m).(previewModal); !ok {
		t.Fatalf("a click on F3 opened %T", top(m))
	}
	m = send(t, m, press(tea.KeyEscape))
	x, y = keyCell(t, m, "1")
	m = send(t, m, clickAt(x, y, 0))
	if _, ok := top(m).(helpModal); !ok {
		t.Errorf("a click on F1 opened %T", top(m))
	}
}

// A click on a tab's number shows the tab; on a folder of the path goes there, the cursor
// on the folder it came from; on the order mark sorts the other way round.
func TestClickOnTheHeader(t *testing.T) {
	m := goldenModel(t, 120, 30, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = enter(t, m, "docs")
	m = send(t, m, newTabKey) // Tab 2, on docs
	m = enter(t, m, "..")
	top := screenLines(m)[0]
	m = send(t, m, clickAt(cellOf(top, "1 "), 0, 0))
	if m.tabs[sideLeft].current != 0 || m.leftPane.path != "/home/user/projects/docs" {
		t.Fatalf("tab 1: current %d, in %s", m.tabs[sideLeft].current, m.leftPane.path)
	}

	top = screenLines(m)[0]
	m = send(t, m, clickAt(cellOf(top, "user/"), 0, 0))
	if m.leftPane.path != "/home/user" || cursorName(t, m.leftPane) != "projects" {
		t.Fatalf("the click on user: in %s on %s", m.leftPane.path, cursorName(t, m.leftPane))
	}

	m = send(t, m, ctrlF(6)) // By size, biggest first
	before := m.leftPane.sort
	top = screenLines(m)[0]
	m = send(t, m, clickAt(cellOf(top, "size"), 0, 0))
	if m.leftPane.sort.key != before.key || m.leftPane.sort.reverse == before.reverse {
		t.Errorf("the click on the order mark: %+v, was %+v", m.leftPane.sort, before)
	}

	// The other pane's header makes it the active one.
	m = send(t, m, clickAt(m.width-2, 0, 0))
	if !m.rightPane.active {
		t.Error("a click on the right header left it inactive")
	}
}

// The wheel scrolls the pane under the pointer, active or not, and takes its cursor along;
// in Brief mode, by a column.
func TestWheelScrollsThePane(t *testing.T) {
	m := goldenModel(t, 80, 8, fixtureHome(), "/home/user/projects", "/home/user/backup")
	rows := m.leftPane.listRows()
	if len(m.leftPane.files) <= rows+wheelStep {
		t.Fatalf("%d entries in %d rows: too few to scroll", len(m.leftPane.files), rows)
	}
	m = send(t, m, wheelAt(3, 2, true))
	if p := m.leftPane; p.viewportY != wheelStep || p.cursor != wheelStep {
		t.Fatalf("down: viewport %d, cursor %d", p.viewportY, p.cursor)
	}
	for range 10 {
		m = send(t, m, wheelAt(3, 2, true))
	}
	if p := m.leftPane; p.viewportY != len(p.files)-rows || p.cursor < p.viewportY {
		t.Fatalf("at the end: viewport %d, cursor %d of %d", p.viewportY, p.cursor, len(p.files))
	}
	m = send(t, m, wheelAt(3, 2, false))
	if p := m.leftPane; p.viewportY != len(p.files)-rows-wheelStep || p.cursor >= p.viewportY+rows {
		t.Fatalf("up: viewport %d, cursor %d", p.viewportY, p.cursor)
	}
	m = send(t, m, alt('t'))
	m.leftPane.viewportY, m.leftPane.cursor = 0, 0
	m = send(t, m, wheelAt(3, 2, true))
	if p := m.leftPane; p.briefColumns()*rows < len(p.files) && p.viewportY != rows {
		t.Errorf("Brief, down: viewport %d, want %d", p.viewportY, rows)
	}
	right := m.rightPane
	m = send(t, m, wheelAt(m.width-3, 2, true)) // Two entries in the right pane: nothing to scroll
	if m.rightPane.viewportY != right.viewportY || !m.leftPane.active {
		t.Errorf("the wheel on the right pane: viewport %d, left active %v", m.rightPane.viewportY, m.leftPane.active)
	}
}

// The wheel scrolls the quick view, and a click on it gives it the keyboard.
func TestWheelScrollsThePanel(t *testing.T) {
	m := goldenModel(t, 80, 8, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = cursorTo(t, m, "notes.txt")
	m = send(t, m, ctrlQ)
	m = send(t, m, wheelAt(m.width-3, 3, true))
	if m.panel.scrollY == 0 {
		t.Fatalf("the wheel did not scroll the quick view: %q", panelText(m))
	}
	m = send(t, m, wheelAt(m.width-3, 3, false))
	if m.panel.scrollY != 0 {
		t.Errorf("up: scroll %d", m.panel.scrollY)
	}
	m = send(t, m, clickAt(m.width-3, 3, 0))
	if !m.panel.focused {
		t.Error("a click on the quick view left it without the keyboard")
	}
	x, y := rowCell(m, sideLeft, 1)
	m = send(t, m, clickAt(x, y, 0))
	if m.panel.focused || m.leftPane.cursor != 1 {
		t.Errorf("a click on the pane: panel focused %v, cursor %d", m.panel.focused, m.leftPane.cursor)
	}
}

// The favorites, the history and the palette take a click on a row and the wheel; a double
// click goes, as Enter does. A click outside the dialog does nothing.
func TestDialogsTakeTheMouse(t *testing.T) {
	now := goldenNow()
	m := fixedClock(fixtureModel(t), &now)
	m.favorites = []string{"/home/user/backup", "/home/user/projects"}
	m = send(t, m, alt('f'))
	fav := func(m model) favoritesModal { return top(m).(favoritesModal) }
	lines := screenLines(m)
	y := -1
	for i, l := range lines {
		if strings.Contains(l, "  /home/user/projects") {
			y = i
		}
	}
	if y < 0 {
		t.Fatalf("no favorite drawn:\n%s", frame(m))
	}
	x := cellOf(lines[y], "/home/user/projects")
	m = send(t, m, clickAt(m.width-2, y, 0)) // In the other pane: nothing
	if fav(m).cursor != 0 || m.rightPane.active {
		t.Fatalf("a click outside: cursor %d, right active %v", fav(m).cursor, m.rightPane.active)
	}
	m = send(t, m, clickAt(x, y, 0))
	if fav(m).cursor != 1 {
		t.Fatalf("a click on the second favorite: cursor %d", fav(m).cursor)
	}
	m = send(t, m, wheelAt(x, y, true))
	if fav(m).cursor != 2 { // The last: the two favorites and the trash
		t.Errorf("the wheel: cursor %d", fav(m).cursor)
	}
	m = send(t, m, wheelAt(x, y, false))
	m = send(t, m, clickAt(x, y, 0)) // With the click before, a double click: go there
	if top(m) != nil || m.leftPane.path != "/home/user/projects" {
		t.Fatalf("a double click: %T open, in %s", top(m), m.leftPane.path)
	}

	m = send(t, m, ctrl('p'))
	lines = screenLines(m)
	y = -1
	for i, l := range lines {
		if strings.Contains(l, "Switch Pane") {
			y = i
		}
	}
	if y < 0 {
		t.Fatalf("no Switch Pane in the palette:\n%s", frame(m))
	}
	now = now.Add(time.Second)
	m = send(t, m, clickAt(5, y, 0))
	if p := top(m).(paletteModal); m.actions[m.paletteMatches("")[p.cursor]].name != "switch_pane" {
		t.Fatalf("the click put the palette on %d", p.cursor)
	}
	m = send(t, m, clickAt(5, y, 0)) // Runs it
	if top(m) != nil || !m.rightPane.active {
		t.Errorf("a double click on Switch Pane: %T open, right active %v", top(m), m.rightPane.active)
	}
}

// No mouse event answers a question, nor reaches anything under it: a click anywhere, of
// any button, and the wheel.
func TestMouseNeverAnswersAQuestion(t *testing.T) {
	events := func(m model) []tea.Msg {
		var out []tea.Msg
		for y := range m.height {
			for x := 0; x < m.width; x += 7 {
				for _, b := range []tea.MouseButton{tea.MouseLeft, tea.MouseRight, tea.MouseMiddle} {
					out = append(out, tea.MouseClickMsg{X: x, Y: y, Button: b}, tea.MouseReleaseMsg{X: x, Y: y, Button: b})
				}
				out = append(out, wheelAt(x, y, true), tea.MouseMotionMsg{X: x, Y: y, Button: tea.MouseLeft})
			}
		}
		return out
	}
	check := func(t *testing.T, m model, want modal) {
		t.Helper()
		answered, open := false, len(m.modals)
		for _, ev := range events(m) {
			m = send(t, m, ev)
			if len(m.modals) != open {
				answered = true
				break
			}
		}
		if answered || fmt.Sprintf("%#v", top(m)) != fmt.Sprintf("%#v", want) {
			t.Errorf("the mouse changed the question: %#v", top(m))
		}
	}
	now := goldenNow()
	m := fixedClock(fixtureModel(t), &now)
	yes := func(*model) tea.Cmd { t.Fatal("a click answered yes"); return nil }
	no := func(*model) tea.Cmd { t.Fatal("a click answered no"); return nil }

	c := newConfirmModal("Delete it?", yes)
	m.openModal(c)
	check(t, m, c)

	m.modals = nil
	a := newAsyncConfirm("Delete for good?", []string{"notes.txt"}, "Delete for good", yes, no)
	m.openBelow(a)
	check(t, m, top(m))

	// A question over the favorites: the favorites below never see the click.
	m.modals = nil
	m = send(t, m, alt('f'))
	m.openModal(c)
	check(t, m, c)
}

// [view] mouse = false: the view asks the terminal for no mouse, and a click does nothing.
func TestMouseOff(t *testing.T) {
	m := fixtureModel(t)
	if got := m.View().MouseMode; got != tea.MouseModeCellMotion {
		t.Errorf("mouse on: mode %v", got)
	}
	off := false
	m.cfg.View.Mouse = &off
	if got := m.View().MouseMode; got != tea.MouseModeNone {
		t.Errorf("mouse off: mode %v", got)
	}
	x, y := rowCell(m, sideRight, 1)
	m = send(t, m, clickAt(x, y, 0))
	if m.rightPane.active {
		t.Error("a click with the mouse off")
	}
}

// [view] mouse is read from the config.
func TestMouseConfig(t *testing.T) {
	cfg, err := readConfig(writeConfig(t, "[view]\nmouse = false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.View.mouseOn() {
		t.Error("mouse = false reads as on")
	}
	if !(viewConfig{}).mouseOn() {
		t.Error("the mouse is off by default")
	}
}

// The wheel moves the cursor of the synchronization plan, a dialog over both panes, and
// never answers its y/n; a click does nothing in it.
func TestWheelOnTheSyncPlan(t *testing.T) {
	left, right := syncSample(t, t.TempDir())
	fixSample(t, filepath.Dir(left), left)
	m := syncKeys(t, newTestModel(t, left, right))
	m = send(t, m, key('1')) // The same entries shown too: rows to scroll
	m = send(t, m, wheelAt(m.width-3, 3, true))
	if sm := syncPlanOf(t, m); sm.cursor != wheelStep {
		t.Fatalf("the wheel on the plan: cursor %d", sm.cursor)
	}
	m = send(t, m, press(tea.KeyEnter)) // Asks y/n
	for y := range m.height {
		m = send(t, m, wheelAt(3, y, true))
		m = send(t, m, clickAt(3, y, 0))
		m = send(t, m, clickAt(3, y, 0))
	}
	if sm := syncPlanOf(t, m); !sm.confirm || sm.cursor != wheelStep || m.jobs.activeCount() != 0 {
		t.Errorf("the mouse during the question: confirm %v, cursor %d, %d jobs", sm.confirm, sm.cursor, m.jobs.activeCount())
	}
}

// The wheel moves the cursor of the jobs panel by a job, and does nothing without jobs.
func TestWheelOnTheJobsPanel(t *testing.T) {
	m := fixtureModel(t)
	m = send(t, m, alt('j'))
	m = send(t, m, wheelAt(3, 3, true))
	if _, ok := top(m).(jobsModal); !ok {
		t.Fatalf("the wheel closed the jobs panel: %T", top(m))
	}
	j := jobsModal{}
	jobs := []jobInfo{{id: 1, state: jobRunning}, {id: 2, state: jobRunning}}
	m.jobList = jobs
	j = j.scroll(&m, wheelStep).(jobsModal)
	if j.id != 2 {
		t.Errorf("down a notch: on job %d", j.id)
	}
	j = j.scroll(&m, -wheelStep).(jobsModal)
	if j.id != 1 {
		t.Errorf("up a notch: on job %d", j.id)
	}
}

// lineWith is the first line of m's screen that has text, and the cell where it starts.
func lineWith(t *testing.T, m model, text string) (x, y int) {
	t.Helper()
	for i, l := range screenLines(m) {
		if c := cellOf(l, text); c >= 0 {
			return c, i
		}
	}
	t.Fatalf("no %q on the screen:\n%s", text, frame(m))
	return 0, 0
}

// The user menu takes a click on an entry and the wheel; a double click runs the entry as
// Enter does. An entry that asks first opens its question, which no click, double or not,
// nor the wheel, ever answers.
func TestMenuDoubleClickNeverAnswers(t *testing.T) {
	m, _, calls := menuModel(t,
		menuEntry{Title: "plain one", Command: "echo %f"},
		menuEntry{Title: "asking one", Command: "echo %f", Confirm: true})
	now := goldenNow()
	m = fixedClock(m, &now)
	m = send(t, m, menuKey)
	x, y := lineWith(t, m, "asking one")
	m = send(t, m, clickAt(x, y, 0))
	if mm := top(m).(menuModal); mm.cursor != 1 {
		t.Fatalf("a click on the second entry: cursor %d", mm.cursor)
	}
	m = send(t, m, wheelAt(x, y, false))
	if mm := top(m).(menuModal); mm.cursor != 0 {
		t.Fatalf("the wheel up: cursor %d", mm.cursor)
	}
	now = now.Add(time.Second)
	m = send(t, m, clickAt(x, y, 0))
	m = send(t, m, clickAt(x, y, 0)) // Double: asks
	if _, ok := top(m).(confirmModal); !ok || len(*calls) != 0 {
		t.Fatalf("a double click on an entry that asks: top %T, ran %v", top(m), *calls)
	}
	for range 3 { // Clicked on, double and single, all over the screen
		for yy := range m.height {
			for xx := 0; xx < m.width; xx += 5 {
				m = send(t, m, clickAt(xx, yy, 0))
				m = send(t, m, clickAt(xx, yy, 0))
				m = send(t, m, wheelAt(xx, yy, true))
			}
		}
		now = now.Add(time.Second)
	}
	if _, ok := top(m).(confirmModal); !ok || len(*calls) != 0 {
		t.Fatalf("the mouse answered the question: top %T, ran %v", top(m), *calls)
	}

	m = send(t, m, press(tea.KeyEscape))
	m = send(t, m, menuKey)
	x, y = lineWith(t, m, "plain one")
	now = now.Add(time.Second)
	m = send(t, m, clickAt(x, y, 0))
	m = send(t, m, clickAt(x, y, 0))
	if top(m) != nil || len(*calls) != 1 {
		t.Errorf("a double click on a plain entry: top %T, ran %v", top(m), *calls)
	}
}

// On search results: a click, Ctrl+click and Shift+click as on any pane; a double click
// goes to the result's folder, as Enter does; a click on the header's path stays (it reads
// "folder: find …", no folder to go up to). The find dialog takes no click.
func TestMouseOnSearchResults(t *testing.T) {
	root, other := findTree(t), realDir(t, t.TempDir())
	m := newTestModel(t, root, other)
	m = send(t, m, tea.WindowSizeMsg{Width: 100, Height: 24})
	now := goldenNow()
	m = fixedClock(m, &now)

	m = send(t, m, findKey)
	fd := top(m)
	for y := range m.height {
		m = send(t, m, clickAt(5, y, 0))
		m = send(t, m, wheelAt(5, y, true))
	}
	if fmt.Sprintf("%#v", top(m)) != fmt.Sprintf("%#v", fd) {
		t.Fatalf("the find dialog changed with clicks: %T", top(m))
	}
	m = send(t, m, press(tea.KeyEscape))
	m = findFor(t, m, "*.go")
	checkHits(t, m)

	m = resultTo(t, m, "a.go")
	i := slices.IndexFunc(m.leftPane.files, func(f file) bool { return f.Shown == "sub/c.go" })
	x, y := rowCell(m, sideLeft, i)
	if got := cellText(screenLines(m)[y], x, len("sub/c.go")); got != "sub/c.go" {
		t.Fatalf("sub/c.go is not drawn at %d,%d: %q", x, y, got)
	}
	m = send(t, m, clickAt(x, y, tea.ModCtrl))
	if _, ok := m.leftPane.selected[m.leftPane.files[i].Path]; !ok || m.leftPane.cursor != i {
		t.Fatalf("Ctrl+click on a result: selected %v, cursor %d", m.leftPane.selected, m.leftPane.cursor)
	}
	x1, y1 := rowCell(m, sideLeft, 1)
	m = send(t, m, clickAt(x1, y1, 0))
	if m.leftPane.cursor != 1 {
		t.Fatalf("a click on the first result: cursor %d", m.leftPane.cursor)
	}
	m = send(t, m, clickAt(x, y, tea.ModShift))
	if n := len(m.leftPane.selected); n != i {
		t.Errorf("Shift+click on the results: %d selected, want %d", n, i)
	}

	top0 := screenLines(m)[0]
	at := cellOf(top0, ": find")
	if at < 0 {
		t.Fatalf("header %q", top0)
	}
	src := m.leftPane.source
	for c := 3; c < at+7; c++ { // The folder searched and what for
		now = now.Add(time.Second)
		m = send(t, m, clickAt(c, 0, 0))
	}
	if m.leftPane.source != src {
		t.Fatalf("a click on the results' header left them, for %s", m.leftPane.path)
	}

	now = now.Add(time.Second)
	m = send(t, m, clickAt(x, y, 0))
	m = send(t, m, clickAt(x, y, 0))
	if f, _ := m.leftPane.cursorFile(); !isLocal(m.leftPane.source) || m.leftPane.path != filepath.Join(root, "sub") || f.Name != "c.go" {
		t.Errorf("a double click on a result went to %T %s, on %q", m.leftPane.source, m.leftPane.path, f.Name)
	}
}

// In the trash, a click on the header's path goes nowhere: Esc or ".." leave it.
func TestBreadcrumbClickInTheTrash(t *testing.T) {
	m := load(t, fixtureModel(t), false, trashSource{}, trashRoot)
	top0 := screenLines(m)[0]
	for c := 2; c < m.leftPane.width; c++ {
		m = send(t, m, clickAt(c, 0, 0))
		m.lastClick = clickMemo{}
	}
	if !isTrash(m.leftPane.source) || m.leftPane.path != trashRoot {
		t.Errorf("a click on %q left the trash for %s", top0, m.leftPane.path)
	}
}

// doubleClickLine double-clicks the first column of text of line y of m's popup or panel:
// the cell of its first non-blank character after the frame.
func doubleClickLine(t *testing.T, m model, y int, now *time.Time) model {
	t.Helper()
	line := screenLines(m)[y]
	x := -1
	for c := 1; c < m.leftPane.width; c++ {
		if s := cellText(line, c, 1); s != " " && s != "│" && s != "" && s != ">" {
			x = c
			break
		}
	}
	if x < 0 {
		t.Fatalf("nothing on line %d: %q", y, line)
	}
	*now = now.Add(time.Second)
	m = send(t, m, clickAt(x, y, 0))
	return send(t, m, clickAt(x, y, 0))
}

// In a palette scrolled down, a double click on the first line shown runs the action on it,
// not another: the first click moves no row under the pointer.
func TestDoubleClickInAScrolledPalette(t *testing.T) {
	now := goldenNow()
	m := fixedClock(goldenModel(t, 80, 16, fixtureHome(), "/home/user/projects", "/home/user/backup"), &now)
	ran := ""
	var actions []action
	for i := range 40 {
		name := fmt.Sprintf("act%02d", i)
		actions = append(actions, action{name: name, title: "Action " + name, run: func(*model) tea.Cmd { ran = name; return nil }})
	}
	m.setActions(append(actions, action{name: "palette", title: "Palette", keys: []string{"f9"}, run: (*model).openPalette}))
	m = send(t, m, press(tea.KeyF9))
	m = send(t, m, press(tea.KeyPgDown))
	m = send(t, m, press(tea.KeyPgDown))
	x, y := lineWith(t, m, "Action act")
	shown := strings.Fields(screenLines(m)[y][len(ansi.Cut(screenLines(m)[y], 0, x)):])[1]
	if shown == "act00" {
		t.Fatalf("the palette did not scroll:\n%s", frame(m))
	}
	m = doubleClickLine(t, m, y, &now)
	if ran != shown || top(m) != nil {
		t.Errorf("a double click on %s ran %q, %T open", shown, ran, top(m))
	}
}

// In a user menu scrolled down, a double click runs the entry clicked.
func TestDoubleClickInAScrolledMenu(t *testing.T) {
	var entries []menuEntry
	for i := range 40 {
		entries = append(entries, menuEntry{Title: fmt.Sprintf("entry%02d", i), Command: "echo %f", Confirm: true})
	}
	m, _, _ := menuModel(t, entries...)
	now := goldenNow()
	m = fixedClock(send(t, m, tea.WindowSizeMsg{Width: 80, Height: 16}), &now)
	m = send(t, m, menuKey)
	m = send(t, m, press(tea.KeyEnd))
	_, y := lineWith(t, m, "entry")
	shown := strings.TrimSpace(strings.Trim(screenLines(m)[y], "│ "))
	if shown == "entry00" {
		t.Fatalf("the menu did not scroll:\n%s", frame(m))
	}
	m = doubleClickLine(t, m, y, &now)
	c, ok := top(m).(confirmModal)
	if !ok || !strings.Contains(c.prompt, shown+" ") {
		t.Errorf("a double click on %s: %#v", shown, top(m))
	}
}

// In a history scrolled down, a double click goes to the folder clicked.
func TestDoubleClickInAScrolledHistory(t *testing.T) {
	base := realDir(t, t.TempDir())
	now := goldenNow()
	m := fixedClock(newTestModel(t, base, base), &now)
	m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 16})
	var h dirHistory
	for i := range 30 {
		dir := filepath.Join(base, fmt.Sprintf("d%02d", i))
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		h = h.push(dir)
	}
	m.leftPane.history = h
	m = send(t, m, alt('h'))
	m = send(t, m, press(tea.KeyEnd))
	_, y := lineWith(t, m, "/d")
	line := strings.TrimSpace(strings.Trim(screenLines(m)[y], "│ •"))
	shown := line[len(line)-3:]
	if shown == "d29" {
		t.Fatalf("the history did not scroll:\n%s", frame(m))
	}
	m = doubleClickLine(t, m, y, &now)
	if want := filepath.Join(base, shown); top(m) != nil || m.leftPane.path != want {
		t.Errorf("a double click on %s went to %s, %T open", shown, m.leftPane.path, top(m))
	}
}

// Two clicks on a row that shows another entry in between (the pane read again) are two
// clicks, not Enter on the entry that came under the pointer.
func TestDoubleClickNeedsTheSameEntry(t *testing.T) {
	now := goldenNow()
	m := fixedClock(fixtureModel(t), &now)
	m = cursorTo(t, m, "locked") // Unreadable: Enter on it goes nowhere
	x, y := rowCell(m, sideLeft, m.leftPane.cursor)
	m = send(t, m, clickAt(x, y, 0))
	p := &m.leftPane
	p.files = slices.Delete(slices.Clone(p.files), 1, 2) // docs gone: src comes under the pointer
	if cursorName(t, *p) != "src" {
		t.Fatalf("on %s", cursorName(t, *p))
	}
	m = send(t, m, clickAt(x, y, 0))
	if m.leftPane.path != "/home/user/projects" {
		t.Errorf("the second click entered %s", m.leftPane.path)
	}
	// A key between the clicks makes them two clicks too.
	now = now.Add(time.Second)
	m = send(t, m, clickAt(x, y, 0))
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyRight})
	m = send(t, m, clickAt(x, y, 0))
	if m.leftPane.path != "/home/user/projects" {
		t.Errorf("clicks around a key entered %s", m.leftPane.path)
	}
}

// The conflict dialog and a text prompt take no mouse event either.
func TestMouseNeverAnswersADialog(t *testing.T) {
	for _, open := range []struct {
		name string
		open func(t *testing.T) model
	}{
		{"conflict", func(t *testing.T) model {
			src, dst := conflictDirs(t, map[string]string{"a.txt": "new"}, map[string]string{"a.txt": "old"})
			return startConflicts(t, src, dst, false)
		}},
		{"input", func(t *testing.T) model {
			m := fixtureModel(t)
			m.openModal(newInputModal("Name: ", func(*model, string) tea.Cmd { t.Fatal("a click submitted"); return nil }))
			return m
		}},
	} {
		t.Run(open.name, func(t *testing.T) {
			m := open.open(t)
			before := fmt.Sprintf("%#v", top(m))
			now := goldenNow()
			m = fixedClock(m, &now)
			for y := range m.height {
				for x := 0; x < m.width; x += 4 {
					m = send(t, m, clickAt(x, y, 0))
					m = send(t, m, clickAt(x, y, 0))
					m = send(t, m, tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseRight})
					m = send(t, m, wheelAt(x, y, true))
				}
			}
			if after := fmt.Sprintf("%#v", top(m)); after != before {
				t.Errorf("the mouse changed the dialog:\n%s\n%s", before, after)
			}
		})
	}
}

// A click on the key bar while the quick view has the keyboard runs the key's action, as the
// key itself does there.
func TestKeyBarClickWithThePanelFocused(t *testing.T) {
	m := fixtureModel(t)
	m = send(t, m, ctrlQ)
	m = send(t, m, press(tea.KeyTab))
	if !m.panel.focused {
		t.Fatal("Tab did not focus the panel")
	}
	x, y := keyCell(t, m, "1")
	m = send(t, m, clickAt(x, y, 0))
	if _, ok := top(m).(helpModal); !ok {
		t.Errorf("a click on F1 with the panel focused opened %T", top(m))
	}
}

// The wheel over the inactive pane scrolls it and leaves it inactive, with its selection.
func TestWheelOverTheInactivePane(t *testing.T) {
	m := goldenModel(t, 80, 8, fixtureHome(), "/home/user/backup", "/home/user/projects")
	sel := m.rightPane.files[2]
	m.rightPane.selected[sel.Path] = sel.ID
	m = send(t, m, wheelAt(m.width-3, 2, true))
	if m.rightPane.active || !m.leftPane.active || m.rightPane.viewportY != wheelStep {
		t.Errorf("right active %v, viewport %d", m.rightPane.active, m.rightPane.viewportY)
	}
	if _, ok := m.rightPane.selected[sel.Path]; !ok || len(m.rightPane.selected) != 1 {
		t.Errorf("selection %v", m.rightPane.selected)
	}
}

// In Brief mode the wheel moves a column at a time, as far as the last one, and back.
func TestWheelInBriefMode(t *testing.T) {
	m := goldenModel(t, 80, 7, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, m, alt('t'))
	p := m.leftPane
	rows, cols := p.listRows(), p.briefColumns()
	columns := (len(p.files) + rows - 1) / rows
	if columns <= cols {
		t.Fatalf("%d entries fit %d columns of %d: nothing to scroll", len(p.files), cols, rows)
	}
	for i := 1; i <= columns; i++ {
		m = send(t, m, wheelAt(3, 2, true))
		want := min(i, columns-cols) * rows
		if p := m.leftPane; p.viewportY != want || p.cursor < p.viewportY || p.cursor >= p.viewportY+rows*cols {
			t.Fatalf("notch %d: viewport %d (want %d), cursor %d", i, p.viewportY, want, p.cursor)
		}
	}
	m = send(t, m, wheelAt(3, 2, false))
	if p := m.leftPane; p.viewportY != (columns-cols-1)*rows {
		t.Errorf("up: viewport %d", p.viewportY)
	}
	checkHits(t, m)
}

// Shift+click selects the entries shown between the cursor and the click: never "..", and
// never a hidden file in between.
func TestShiftClickSkipsHiddenAndParent(t *testing.T) {
	src := newFixtureFS(map[string]string{"/d/a": "", "/d/.b": "", "/d/c": "", "/d/.e": "", "/d/f": "", "/x/y": ""})
	m := goldenModel(t, 80, 24, src, "/d", "/x")
	m = send(t, m, alt('.')) // Hide them
	names := func() []string {
		var out []string
		for _, f := range m.leftPane.files {
			out = append(out, f.Name)
		}
		return out
	}
	if got := names(); !slices.Equal(got, []string{"..", "a", "c", "f"}) {
		t.Fatalf("shown %q", got)
	}
	x, y := rowCell(m, sideLeft, 3)
	m = send(t, m, clickAt(x, y, tea.ModShift)) // From ".." to f
	var sel []string
	for p := range m.leftPane.selected {
		sel = append(sel, p)
	}
	slices.Sort(sel)
	if !slices.Equal(sel, []string{"/d/a", "/d/c", "/d/f"}) {
		t.Errorf("selected %q", sel)
	}
}

// A path shortened to "…" in the header: a click on the "…" goes to the folder it stands
// for, the last of those it hides; on a folder's first letter, to that folder.
func TestBreadcrumbClickOnAShortenedPath(t *testing.T) {
	m := goldenModel(t, 28, 12, fixtureHome(), "/home/user/projects/docs", "/home/user/backup")
	top0 := screenLines(m)[0]
	if !strings.Contains(top0, "…/p/docs") {
		t.Fatalf("header %q", top0)
	}
	in := send(t, m, clickAt(cellOf(top0, "…"), 0, 0))
	if in.leftPane.path != "/home/user" {
		t.Errorf("a click on … went to %s", in.leftPane.path)
	}
	in = send(t, m, clickAt(cellOf(top0, "p/"), 0, 0))
	if in.leftPane.path != "/home/user/projects" || cursorName(t, in.leftPane) != "docs" {
		t.Errorf("a click on p went to %s", in.leftPane.path)
	}
}

// historyOf makes n folders under base, d00 to d(n-1), and a history that visited them in
// that order.
func historyOf(t *testing.T, base string, n int) dirHistory {
	t.Helper()
	var h dirHistory
	for i := range n {
		dir := filepath.Join(base, fmt.Sprintf("d%02d", i))
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		h = h.push(dir)
	}
	return h
}

// A list scrolled down in a short box shows from its start again in a box tall enough: the
// history and the palette.
func TestListsFillATallerBox(t *testing.T) {
	base := realDir(t, t.TempDir())
	m := send(t, newTestModel(t, base, base), tea.WindowSizeMsg{Width: 80, Height: 16})
	m.leftPane.history = historyOf(t, base, 30)
	m = send(t, m, alt('h'))
	m = send(t, m, press(tea.KeyEnd))
	if strings.Contains(frame(m), "/d29") {
		t.Fatalf("the history did not scroll:\n%s", frame(m))
	}
	m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 60})
	if !strings.Contains(frame(m), "/d29") || !strings.Contains(frame(m), "/d00") {
		t.Errorf("a taller box shows part of the history:\n%s", frame(m))
	}
	m = send(t, m, press(tea.KeyUp)) // A key keeps the top where the taller box put it
	if hm := top(m).(historyModal); hm.top != 0 {
		t.Errorf("history top %d in a box for all of it", hm.top)
	}

	m = send(t, send(t, m, press(tea.KeyEscape)), tea.WindowSizeMsg{Width: 80, Height: 16})
	m = send(t, m, ctrl('p'))
	for range 20 {
		m = send(t, m, press(tea.KeyPgDown))
	}
	first := m.actions[m.paletteMatches("")[2]].title // Switch Pane: the key bar never has it
	if strings.Contains(frame(m), first) {
		t.Fatalf("the palette did not scroll:\n%s", frame(m))
	}
	m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 200})
	if !strings.Contains(frame(m), first) {
		t.Errorf("a taller box shows part of the palette:\n%s", frame(m))
	}
}

// A Ctrl+click and then a click on the same entry are two clicks: the second never presses
// Enter.
func TestCtrlClickThenClickIsNoDoubleClick(t *testing.T) {
	now := goldenNow()
	m := fixedClock(fixtureModel(t), &now)
	m = cursorTo(t, m, "docs")
	x, y := rowCell(m, sideLeft, m.leftPane.cursor)
	m = send(t, m, clickAt(x, y, tea.ModCtrl))
	m = send(t, m, clickAt(x, y, 0))
	if m.leftPane.path != "/home/user/projects" || len(m.leftPane.selected) != 1 {
		t.Errorf("Ctrl+click and click: in %s, %d selected", m.leftPane.path, len(m.leftPane.selected))
	}
	m = send(t, m, clickAt(x, y, tea.ModShift))
	m = send(t, m, clickAt(x, y, 0))
	if m.leftPane.path != "/home/user/projects" {
		t.Errorf("Shift+click and click: in %s", m.leftPane.path)
	}
}

// A directory pushed on the history between two clicks moves the rows: the second click
// finds another entry, and is a click of its own.
func TestDoubleClickAcrossAHistoryChange(t *testing.T) {
	base := realDir(t, t.TempDir())
	now := goldenNow()
	m := fixedClock(send(t, newTestModel(t, base, base), tea.WindowSizeMsg{Width: 80, Height: 30}), &now)
	m.leftPane.history = historyOf(t, base, 5)
	m = send(t, m, alt('h'))
	x, y := lineWith(t, m, "/d02")
	m = send(t, m, clickAt(x, y, 0))
	extra := filepath.Join(base, "extra")
	if err := os.Mkdir(extra, 0o755); err != nil {
		t.Fatal(err)
	}
	m.leftPane.history = m.leftPane.history.push(extra)
	m = send(t, m, clickAt(x, y, 0))
	if _, ok := top(m).(historyModal); !ok || m.leftPane.path != base {
		t.Errorf("the second click went to %s, %T open", m.leftPane.path, top(m))
	}
}
