package twin

import (
	"errors"
	"fmt"
	"image/color"
	"io/fs"
	"log"
	"os"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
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
	// BrokenLink marks a symbolic link whose target cannot be reached: it is gone, the link
	// loops, or its path goes through a file. Such a link is listed as a file.
	BrokenLink bool
	// ID tells this file from another one that later takes its name; zero when the source
	// cannot tell (see fileID).
	ID fileID
	// Owner is the name of the user who owns the entry, or their uid when it has no name;
	// empty when the source does not say. Looked up with the listing (see ownerName), so
	// that the status bar only reads it.
	Owner string
	// LinkTarget is what a symlink points to, as written in the link; empty otherwise.
	LinkTarget string
	// Trash is the record of an item at the top of the trash (see trashSource); nil for
	// every other entry. It is never changed once listed.
	Trash *trashEntry
	// Shown is what a pane shows in place of Name, "" to show Name: a search result's path
	// below the folder searched (see searchSource). Operations go by Name and Path only.
	Shown string
}

// dotted reports whether f is a hidden file, or for a search result, below a hidden folder:
// a name shown with a dot at the start of it or of any of its folders.
func (f file) dotted() bool {
	n := f.shownName()
	return strings.HasPrefix(n, ".") || strings.Contains(n, "/.")
}

// shownName is the name a pane shows for f: Shown if it has one, else Name.
func (f file) shownName() string {
	if f.Shown != "" {
		return f.Shown
	}
	return f.Name
}

// fileID identifies a file as it was listed: the device and inode of the entry itself (a
// symlink's own, not its target's), and its birth time where the filesystem keeps one,
// since a deleted file's inode number is soon given to a new one. Nothing that changes
// with the file's content or attributes is part of what same compares: a file written to,
// renamed or chmod'ed is the same file. The zero value means unknown.
//
// Three checks use it, each for its own question:
//
//	same       is this the same inode?        panesShowing: a directory under two paths
//	stillIs    may the selection keep it?     applyListing: unknown passes, a chmod keeps it
//	unchanged  may an operation act on it?    delete, planBatch, transferFiles: also the
//	                                          change time without a birth time, and a file
//	                                          that cannot be looked at is refused
type fileID struct {
	dev, ino uint64
	btime    int64 // Nanoseconds since the epoch; 0 when the filesystem has none
	// ctime is when the inode last changed, in nanoseconds. Only the check right before an
	// operation (unchanged) looks at it, and only without a birth time.
	ctime int64
}

// known reports whether the source could identify the file.
func (id fileID) known() bool { return id != fileID{} }

// same reports whether id and other are both known and the same file. A birth time missing
// on either side is not compared.
func (id fileID) same(other fileID) bool {
	if !id.known() || !other.known() || id.dev != other.dev || id.ino != other.ino {
		return false
	}
	return id.btime == 0 || other.btime == 0 || id.btime == other.btime
}

// stillIs reports whether a file listed as id can be taken for the one found as now: the
// same file, or either unknown (the path then has to do).
func (id fileID) stillIs(now fileID) bool {
	return !id.known() || !now.known() || id.same(now)
}

// fileConflict represents a file that already exists at the destination.
type fileConflict struct {
	Source      file
	Destination string
	// DestinationID is what the plan found at Destination: overwriting it replaces only
	// that file, never one that took its place while the user was deciding.
	DestinationID fileID
	// Existing describes what the plan found at Destination, for the conflict dialog: its
	// size, mode and time, and its type as it is, a symlink not followed.
	Existing file
}

// overwrite is the conflict as an item of the batch whose destination may be replaced.
func (c fileConflict) overwrite() transferItem {
	return transferItem{file: c.Source, replace: true, dstID: c.DestinationID, existing: c.Existing}
}

// terminalEnv is what Twin reads from its environment about the terminal, once, at start.
// newModel leaves it empty, so tests draw the same whatever terminal runs them.
type terminalEnv struct {
	nerdFont bool   // The terminal comes with Nerd Font symbols: see nerdFontTerminal
	lsColors string // The LS_COLORS variable
	// asciiOnly: the terminal's font has little beyond ASCII (the Linux console), so the
	// job strip and the jobs panel draw their glyphs in ASCII; see jobGlyphsFor.
	asciiOnly bool
	// kitty: the terminal draws pictures through the Kitty graphics protocol with Unicode
	// placeholders (kitty, Ghostty); tmux: Twin runs inside tmux. See preview_kitty.go.
	kitty, tmux bool
	// picturePixels and pictureSide are the most pixels and the longest side a picture is
	// sent with through the Kitty protocol, 0 for twin-fm's (kittyMaxPixels, any side),
	// and pictureUncompressed sends its PNG not compressed: a Session's host's, never
	// read from the environment. See preview_kitty.go.
	picturePixels, pictureSide int
	pictureUncompressed        bool
}

// readTerminalEnv reads the terminal's environment through getenv.
func readTerminalEnv(getenv func(string) string) terminalEnv {
	term := getenv("TERM")
	kitty := term == "xterm-kitty" || term == "xterm-ghostty" || getenv("KITTY_WINDOW_ID") != "" || getenv("TERM_PROGRAM") == "ghostty"
	return terminalEnv{nerdFont: nerdFontTerminal(getenv), lsColors: getenv("LS_COLORS"), asciiOnly: term == "linux" || term == "dumb",
		kitty: kitty, tmux: getenv("TMUX") != ""}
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
	notice    string            // Latest notice (see notify), shown while there is no toast
	noticeID  int               // Identifies the notice a noticeExpiredMsg is meant for
	errLog    []logEntry        // Every error reported, oldest first
	actions   []action          // Every action with its keys, in hint-bar order; see actions.go
	keymap    map[string]action // The action each key runs; set with actions by setActions
	favorites []string
	drives    []string

	favoritesSave int  // Number of the last save of the favorites, 0 if none; see saveOnExit
	stateUnread   bool // The state file could not be read at start: the favorites are not its

	width, height int    // Size of the terminal; see resize
	laidBars      []int  // The bar heights the panes were last sized for; see relayout
	home          string // The user's home, which pane headers write as "~"; "" in tests
	shellLevel    int    // TWIN_SHELL_LEVEL at start: the Twin shells this Twin runs in; see shell.go

	// gitCache holds the git status of each repository the panes show (see pane_git.go);
	// gitErrs are the roots whose failure the log has already, so that it is not reported
	// at every reload.
	gitCache *gitCache
	gitErrs  map[string]bool
	// mux is the terminal multiplexer Twin runs in, found once (multiplexer.go); shared
	// between copies of the model.
	mux *muxCache
	// now is the clock the ages in the panes count from: time.Now, fixed in tests so that
	// a snapshot shows the same ages at every run.
	now func() time.Time
	// keyClock times how long a dialog that came up by itself has been there to answer, so
	// that a key typed for something else does not answer it (see conflictGuard): time.Now,
	// a clock that steps on at every reading in tests. It times double clicks too.
	keyClock func() time.Time
	// pluginMoved is when a plugin's reply last moved a cursor, a selection or a pane, by
	// keyClock: the operations of pluginGuarded refuse for pluginMoveGuard after it, so a
	// key pressed in that instant never acts on what the plugin chose (plugin_reply.go).
	pluginMoved time.Time
	// inputs counts what the user gave Twin (userInput): a plugin's reply moves nothing if it
	// grew since the request (plugin_reply.go).
	inputs uint64
	// lastClick is the last click of the mouse, to tell a double click (see mouse.go).
	lastClick clickMemo
	// onScreen is what the panes show and since when, for drags out of a Session's window
	// (drag_screen.go).
	onScreen screenSeen

	styles styles // Built from the config's theme for this terminal; see restyle
	// styleGen counts the restyles, so that the preview cache never hands out a document
	// styled for another theme (see preview.go).
	styleGen int
	profile  colorprofile.Profile // Colours the terminal has; Unknown counts as true colour
	lightBG  bool                 // The terminal said its background is light; dark until then
	termBg   color.Color          // The terminal's background as it said; nil until then
	// colorsDropped: the log says already that this config's [theme.colors] are not used.
	colorsDropped bool

	env terminalEnv // What the environment says about the terminal; empty in tests

	// The watcher of the panes' directories (see watch.go): nil while not watching.
	// newWatcher starts one; nil means never (tests, unless they give one). watchGen numbers
	// the starts, watchSeq the calls to set and watchTimers the panes' timers; watchErrs are
	// the failures reported already. watchTick is tea.Tick, which tests replace.
	watcher     dirWatcher
	newWatcher  func() (dirWatcher, error)
	watchGen    int
	watchSeq    int
	watchTimers int
	watchErrs   map[string]bool
	watchTick   func(time.Duration, func(time.Time) tea.Msg) tea.Cmd

	cfg         config    // The config file as last read without a mistake
	configPath  string    // config.toml, watched for changes; "" when there is none (tests)
	configStamp fileStamp // The config file as last read
	ezaStamp    ezaStamp  // The eza theme file as last read, with [theme] eza (eza_theme.go)
	statePath   string    // Where the state is saved; "" when it is not (tests)
	startErr    error     // From reading the config and the state; Init reports it

	// driveList is the block devices as lsblk last listed them (drives.go); read is false
	// until the first listing.
	driveList driveListing
	driveSeq  int // Numbers the listings asked for; an older one is dropped
	// driveDone is the number of the last listing that came back (driveSeq while none is
	// under way), driveErr what it failed with ("" when it did not): the drive picker's
	// "reading" and its note (modal_drives.go). driveDoing is what the picker started on
	// a device and has no result for yet ("mounting"), by device path; a new map on every
	// change.
	driveDone  int
	driveErr   string
	driveDoing map[string]string

	jobs *jobManager // Copies, moves, deletes and trashes, queued and running; see jobs.go
	// What the job strip and the jobs panel show (see view_jobs.go): the jobs as Update last
	// saw them, at jobsAt, and the finished jobs the strip shows for a moment (jobFlashes,
	// by id). syncJobs sets them after every message, so that View draws what the layout
	// was made for.
	jobList    []jobInfo
	jobsAt     time.Time
	jobFlashes []int
	// undo holds the operations Ctrl+Z can put back, the last one on top; see undo.go.
	undo undoStack
	// frecency ranks the directories the favorites show under Recent; see history.go.
	frecency frecencyState
	// tabs are the tabs of each side, by sideLeft and sideRight; leftPane and rightPane are
	// the ones shown. lastPaneID is the highest id a pane was given. See tabs.go.
	tabs       [2]tabSet
	lastPaneID int
	// panel is the quick view or the info shown in place of the inactive pane; see panel.go.
	panel sidePanel
	// previews runs the viewer's and quick view's previews and caches them (see preview.go),
	// shared between the model's copies like gitCache; viewSeq numbers the viewer's requests.
	previews *previewRunner
	viewSeq  int
	// kitty is the pictures sent to the terminal and its cell size; see preview_kitty.go.
	kitty kittyState

	// cmdHistory is the command line's history (cmdline_history.go), shared between the
	// model's copies; cmdDraft the line typed while the command line is closed;
	// historyWarned says a failure of the history file was reported already. See cmdline.go.
	cmdHistory    *cmdHistory
	cmdDraft      cmdDraft
	historyWarned bool
	// compSeq numbers the command line's completions (cmdline_complete.go).
	compSeq int
	// toastHeld, noticeHeld: the toast's or the notice's time ran out while the command line
	// hid it; it starts again when the line closes (see releaseToasts).
	toastHeld, noticeHeld bool

	// searches are the finds under way (see search_source.go), cancelled when Twin quits;
	// findSpec is the last one started, which the find dialog offers again.
	searches []*searchSource
	findSpec findSpec

	// sshHosts are the hosts of the user's ssh config as last read (ssh_hosts.go), for the
	// connect dialog; sshDropped the names left out as unusable. sshSeq numbers the reads
	// (an older result is dropped); sshErr is the error last reported, so the same one is
	// reported once.
	sshHosts   []sshHost
	sshDropped int
	sshSeq     int
	sshErr     string
	// sftp holds the SFTP connections (ssh_transport.go), shared between the model's copies;
	// syncConns closes those no pane holds.
	sftp *sshRegistry
	// remotes are the recent SFTP targets of the Connect dialog (modal_connect.go), newest
	// first, as the state file had them at start or last saved.
	remotes []savedRemote
	// remoteSaves is this session's changes to them, which every save replays; dialSeq
	// numbers the connections the dialogs make (dialSFTP).
	remoteSaves remoteSaves
	dialSeq     int
	// planning are the sources that are not local of the copies being planned
	// (planTransferInto: source and destination) and of the folders being made on a server
	// (createFolderCmd), one entry each, so that their connections stay open until the
	// result is in (see holdsSource). Copied before a change: model copies share it.
	planning []Source
}

// initialModel creates the model Twin starts with: the left pane on the working directory,
// the right one where it was when Twin last quit, each side with the tabs it had then (the
// left one's first on the working directory), and the keys and favorites from the config
// and the state.
func initialModel() model {
	m, err := loadModel(readTerminalEnv(os.Getenv))
	if err != nil {
		log.Fatal(err)
	}
	return m
}

// loadModel is initialModel for the terminal env, or the error of a working directory that
// cannot be read: what a Session (session.go) starts from too.
func loadModel(env terminalEnv) (model, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return model{}, err
	}
	var errs []error
	stateFile, err := statePath()
	errs = append(errs, err)
	st, err := readState(stateFile)
	unread := err != nil
	if unread {
		errs = append(errs, fmt.Errorf("%w; Twin saves no favorites or history until it starts with the file fixed or removed", err))
	}

	m := newModel(cwd, startDir(st.RightDir, cwd))
	m.env = env
	m.shellLevel = shellLevelOf(os.Getenv)
	m.statePath = stateFile
	m.stateUnread = unread
	m.home, _ = os.UserHomeDir() // Without one, headers write paths in full
	m.newWatcher = newFSWatcher
	m.favorites = st.Favorites
	m.frecency.known = st.Frecency
	m.remotes = validRemotes(st.Remotes)
	if m.favorites == nil {
		m.favorites = getStandardPaths()
	}
	drives, err := getMountedDrives()
	m.drives = drives
	errs = append(errs, err)

	if path, err := configPath(); err != nil {
		errs = append(errs, err)
	} else {
		m.configPath, m.configStamp = path, stampOf(path)
		c, actions, err := loadConfig(path)
		if err == nil {
			m.setConfig(c, actions)
			m.ezaStamp = c.Theme.eza.stamp
			errs = append(errs, c.Theme.eza.err)
		}
		errs = append(errs, err) // With a mistake in the file, the default keys stay
	}
	if st.Tabs != nil { // After the config, whose order and hidden files the tabs start from
		m.restoreTabs(st.Tabs, cwd, startDir(st.RightDir, cwd), isDirectory)
	}
	m.frecency.zoxided = m.cfg.History.Zoxide   // Init asks zoxide
	if path, err := historyPath(); err == nil { // Else statePath has said why already
		m.cmdHistory = newCmdHistory(path, m.cfg.Shell.historySize()) // Init loads it
	}
	m.startErr = errors.Join(errs...)
	return m, nil
}

// newModel returns a model with the left pane, active, on left and the right one on right,
// with the default keys and no favorites. Init loads the panes.
func newModel(left, right string) model {
	m := model{
		leftPane:  newPane(0, localFS{}, left),
		rightPane: newPane(1, localFS{}, right),
		now:       time.Now,
		keyClock:  time.Now,
		gitCache:  newGitCache(),
		mux:       newMuxCache(newMuxProbe()),
		previews:  newPreviewRunner(),
		jobs:      newJobManager(defaultJobConcurrency),
		watchTick: tea.Tick,
		// No file: a test never touches the real history.
		cmdHistory: newCmdHistory("", 0),
		sftp:       newSSHRegistry(),
	}
	m.leftPane.active = true
	m.setActions(defaultActions())
	m.restyle()
	return m
}

// activePane is the pane the keyboard acts on; copy and move go from it to the inactive one.
func (m *model) activePane() *pane {
	if m.rightPane.active {
		return &m.rightPane
	}
	return &m.leftPane
}

// panes returns both panes, left first.
func (m *model) panes() [2]*pane {
	return [2]*pane{&m.leftPane, &m.rightPane}
}

// panesShowing returns the panes on directory dir of src, whose identity is dirID: under
// that path, or another one that leads there through a symlink.
func (m *model) panesShowing(src Source, dir string, dirID fileID) []*pane {
	var showing []*pane
	for _, p := range m.panes() {
		if p.source == src && (p.path == dir || p.dirID.same(dirID)) {
			showing = append(showing, p)
		}
	}
	return showing
}

func (m *model) inactivePane() *pane {
	if m.rightPane.active {
		return &m.leftPane
	}
	return &m.rightPane
}

// notify shows text in the status bar, as a notice rather than an error, until the
// returned command expires it; an error toast hides it. It is not logged.
func (m *model) notify(text string) tea.Cmd {
	m.notice = text
	m.noticeID++
	id := m.noticeID
	return tea.Tick(toastDuration, func(time.Time) tea.Msg { return noticeExpiredMsg{id: id} })
}

// noticeExpiredMsg ends the notice with id, unless a newer one restarted the timer.
type noticeExpiredMsg struct {
	id int
}

func (msg noticeExpiredMsg) apply(m *model) tea.Cmd {
	if msg.id == m.noticeID {
		if m.cmdlineOnTop() { // Hidden by the command line: its time starts when it closes
			m.noticeHeld = true
			return nil
		}
		m.notice = ""
	}
	return nil
}

// startErrorMsg carries what went wrong reading the config and the state at start.
type startErrorMsg struct {
	err error
}

func (msg startErrorMsg) apply(m *model) tea.Cmd { return m.reportError(msg.err) }

// Init loads both panes, asks the terminal for its background (for the theme's light or
// dark mode), reports what went wrong reading the config and the state, starts watching
// the config file and the panes' directories, and reads zoxide's directories if the config
// says to.
func (m model) Init() tea.Cmd { return m.initCmd(tea.RequestBackgroundColor) }

// initCmd is Init with background as the request for the terminal's background: nil in a
// Session, whose host sends the colours (session.go).
func (m model) initCmd(background tea.Cmd) tea.Cmd {
	cmds := []tea.Cmd{m.leftPane.initialLoadCmd(), m.rightPane.initialLoadCmd(), background}
	if err := m.startErr; err != nil {
		cmds = append(cmds, func() tea.Msg { return startErrorMsg{err: err} })
	}
	if level := m.shellLevel; level > 0 {
		cmds = append(cmds, func() tea.Msg { return shellNestedMsg{level: level} })
	}
	if m.configPath != "" {
		cmds = append(cmds, watchConfigCmd(m.configPath, m.configStamp, m.ezaStamp))
	}
	if m.cfg.History.Zoxide {
		cmds = append(cmds, zoxideCmd())
	}
	if m.cmdHistory.path != "" {
		cmds = append(cmds, loadHistoryCmd(m.cmdHistory))
	}
	if m.newWatcher != nil && m.cfg.View.watchOn() {
		cmds = append(cmds, startWatchCmd(m.watchGen, m.newWatcher))
	}
	return tea.Batch(cmds...)
}
