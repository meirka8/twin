package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"time"

	tea "charm.land/bubbletea/v2"
)

// file represents a file or directory entry.
type file struct {
	Name    string
	Path    string
	Size    int64
	Mode    fs.FileMode
	ModTime time.Time
	IsDir   bool
	// IsParent marks the synthetic ".." entry. It is only for navigation and is
	// never a target of selection or file operations.
	IsParent bool
	// IsSymlink marks a symbolic link. IsDir then describes the link's target, so a link
	// to a directory is entered like one, but operations act on the link itself.
	IsSymlink bool
}

// fileConflict represents a file that already exists at the destination.
type fileConflict struct {
	Source      file
	Destination string
}

// logEntry is one line of the error log.
type logEntry struct {
	time time.Time
	text string
}

// model is the main application model.
type model struct {
	leftPane  pane
	rightPane pane
	modals    []modal // Open dialogs, the one on top last; see modal.go
	quitting  bool
	toast     string            // Latest error, shown in the status bar until it expires
	toastID   int               // Identifies the toast a toastExpiredMsg is meant for
	errLog    []logEntry        // Every error reported, oldest first
	actions   []action          // Every action with its keys, in hint-bar order; see actions.go
	keymap    map[string]action // The action each key runs; set with actions by setActions
	favorites []string
	drives    []string

	favoritesSave int  // Number of the last save of the favorites, 0 if none; see saveOnExit
	stateUnread   bool // The state file could not be read at start: the favorites are not its

	width, height int // Size of the terminal; see resize

	cfg         config    // The config file as last read without a mistake
	configPath  string    // config.toml, watched for changes; "" when there is none (tests)
	configStamp fileStamp // The config file as last read
	statePath   string    // Where the state is saved; "" when it is not (tests)
	startErr    error     // From reading the config and the state; Init reports it
}

// initialModel creates the model Twin starts with: the left pane on the working directory,
// the right one where it was when Twin last quit, and the keys and favorites from the
// config and the state.
func initialModel() model {
	cwd, err := os.Getwd()
	if err != nil {
		log.Fatal(err)
	}
	var errs []error
	stateFile, err := statePath()
	errs = append(errs, err)
	st, err := readState(stateFile)
	unread := err != nil
	if unread {
		errs = append(errs, fmt.Errorf("%w; Twin saves no favorites until it starts with the file fixed or removed", err))
	}

	m := newModel(cwd, startDir(st.RightDir, cwd))
	m.statePath = stateFile
	m.stateUnread = unread
	m.favorites = st.Favorites
	if m.favorites == nil {
		m.favorites = getStandardPaths()
	}
	m.drives = getMountedDrives()

	if path, err := configPath(); err != nil {
		errs = append(errs, err)
	} else {
		m.configPath, m.configStamp = path, stampOf(path)
		c, actions, err := loadConfig(path)
		if err == nil {
			m.setConfig(c, actions)
		}
		errs = append(errs, err) // With a mistake in the file, the default keys stay
	}
	m.startErr = errors.Join(errs...)
	return m
}

// newModel returns a model with the left pane, active, on left and the right one on right,
// with the default keys and no favorites. Init loads the panes.
func newModel(left, right string) model {
	m := model{
		leftPane:  newPane(0, localFS{}, left),
		rightPane: newPane(1, localFS{}, right),
	}
	m.leftPane.active = true
	m.setActions(defaultActions())
	return m
}

// activePane is the pane the keyboard acts on; copy and move go from it to the inactive one.
func (m *model) activePane() *pane {
	if m.rightPane.active {
		return &m.rightPane
	}
	return &m.leftPane
}

func (m *model) inactivePane() *pane {
	if m.rightPane.active {
		return &m.leftPane
	}
	return &m.rightPane
}

// startErrorMsg carries what went wrong reading the config and the state at start.
type startErrorMsg struct {
	err error
}

func (msg startErrorMsg) apply(m *model) tea.Cmd { return m.reportError(msg.err) }

// Init loads both panes, reports what went wrong reading the config and the state, and
// starts watching the config file.
func (m model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.leftPane.reloadCmd(""), m.rightPane.reloadCmd("")}
	if err := m.startErr; err != nil {
		cmds = append(cmds, func() tea.Msg { return startErrorMsg{err: err} })
	}
	if m.configPath != "" {
		cmds = append(cmds, watchConfigCmd(m.configPath, m.configStamp))
	}
	return tea.Batch(cmds...)
}
