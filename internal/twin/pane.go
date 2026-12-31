package twin

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// pane is one of the two file listing panels: a directory of a Source, with a cursor, a
// selection and a quick search. Update hands it the keys no action or modal takes.
type pane struct {
	id        int
	source    Source            // Where the entries come from
	path      string            // Directory shown, in the source's own terms
	all       []file            // The directory's entries in the order of sort, ".." first if any
	files     []file            // The entries shown: all, less what the filters hide; see arrange
	selected  map[string]fileID // Selected files: path → identity when selected; see applyListing
	cursor    int
	active    bool
	viewportY int             // Top of the visible area in the file list
	height    int             // Height of the pane's content, inside its border
	width     int             // Width of the pane's content, inside its border
	search    textinput.Model // Quick-search query
	searching bool            // Opened by quick_search: takes typed keys while empty (typing)
	loadSeq   int             // Number of the last listing asked for; see loadDirectoryCmd
	pending   int             // loadSeq of a listing asked for and not answered yet; 0 if none
	// pendingSrc and pendingDir are what the listing pending asks for: the source and the
	// folder. Only ask sets them.
	pendingSrc Source
	pendingDir string
	shownSeq   int    // Number of the listing shown, -1 before the first
	dirID      fileID // Identity of the directory shown, if its source tells
	// realDir is the real path of the directory shown as its listing found it, for a source
	// that tells (a realDirSource: SFTP); "" if not known. Remote operations act only while
	// the directory still leads there (see sftpSource.workFolder).
	realDir string
	// complete: the listing shown has every entry of the directory; false when it could
	// not be read, or some of its entries could not (the log says why). Compare needs it.
	complete bool
	mode     listingMode // Full or Brief; see pane_view.go
	sort     sortSpec    // The order of the entries; see sort.go
	sortSeq  int         // Number of the last sorting asked for; see sortBy
	watch    watchBurst  // Changes the watcher saw, not reloaded yet; see watch.go
	// hideHidden hides the entries whose names start with a dot (Alt+.).
	hideHidden bool
	// filter is the quick filter (Ctrl+F): only the names that match it are shown. It is
	// focused while it is being typed (see filterModal), and cleared when the pane goes to
	// another directory.
	filter textinput.Model
	// selectionLost: a reload took away every selected file (they changed on disk, or the
	// directory was replaced). Copy, move and delete then refuse, rather than act on the
	// entry under the cursor the user never chose; the next key in the pane clears it.
	selectionLost bool
	// ranging is what the Shift+Up / Shift+Down under way does to the entries it passes
	// over; any other key ends it (see rangeStep in select.go).
	ranging rangeMode

	// What the header and the git column show (see pane_header.go), each from a command
	// run after a listing. git is the status of the repository the directory is in, nil
	// outside one, on another source or with git off; gitMarks are the marks of the
	// entries listed, by name, the clean ones left out; gitSeq is the listing they are for.
	git      *gitStatus
	gitMarks map[string]gitMark
	gitSeq   int
	gitAsked bool // A git status was asked for since the pane was made
	// gitRoot is the repository the last status installed was asked for, "" outside one:
	// set even when there was no status to show (git missing, a failure), so that moving
	// inside such a repository does not run git again (see gitCmd).
	gitRoot string
	// heads are the HEADs of the listed folders that are tops of repositories, by path, and
	// headsSeq the listing they are for; see folder_branches.go.
	heads    map[string]folderHead
	headsSeq int
	// headsBusy: a FolderHeads of this pane is on its way (at most one is); headsAgain: a
	// listing came meanwhile, whose heads are read when it returns. See headsCmd.
	headsBusy, headsAgain bool
	headsFor              string // headsKey of the listing the heads shown are of; see listedHeadsCmd

	free int64 // Bytes free on the directory's filesystem; see freeKnown
	// itemCount is how many entries the pane shows, and totalCount how many the listing
	// has, ".." left out of both, for the footer.
	itemCount, totalCount int
	// freeKnown: the source reported free space for the directory shown.
	freeKnown bool
	// back is the local directory the pane was in when it entered a nestedSource (the
	// trash), where leaving it takes the pane; "" for the home directory.
	back string
	// history is the pane's Back and Forward list; see history.go.
	history dirHistory
	// sizing is the sizes of the folders counted (Space, Size All Folders) and the walk
	// counting them; see dirsize.go.
	sizing dirSizing

	// stale: the pane was hidden as a tab (see hide) and has not shown a listing of its own
	// since it came back, so it may show what is no longer there.
	stale bool
}

// newPane returns an empty pane on dir of src; loadDirectoryCmd fills it.
func newPane(id int, src Source, dir string) pane {
	search := textinput.New()
	search.Focus() // It only gets the keys pane.update passes on to it
	filter := textinput.New()
	filter.Prompt = ""                                 // The pane draws its own; see filterLine
	filter.SetStyles(inputStyles(lipgloss.NewStyle())) // No blinking; filterLine gives the colours
	filter.KeyMap.Paste.SetEnabled(false)              // The terminal's paste comes as a tea.PasteMsg
	return pane{id: id, source: src, path: dir, selected: make(map[string]fileID), search: search, filter: filter, sort: defaultSort, shownSeq: -1}
}

// boxSize is the size of the pane on screen, border included. Modals shown in place of
// the pane fill the same box.
func (p pane) boxSize() (width, height int) {
	return p.width + paneBorder, p.height + paneBorder
}

// listRows is how many entries the pane shows: every line of its content, since its
// path is in its top border, but the filter line's.
func (p pane) listRows() int {
	if p.filterShown() {
		return max(p.height-1, 0)
	}
	return max(p.height, 0)
}

// filterShown reports whether the pane draws its filter line: while the filter is typed or
// set, in a pane with a row for an entry below it.
func (p pane) filterShown() bool {
	return (p.filter.Focused() || p.filter.Value() != "") && p.height >= 2
}

// directoryLoadedMsg is a listing from loadDirectoryCmd, for the pane with paneID.
type directoryLoadedMsg struct {
	paneID    int
	seq       int // The pane's loadSeq when it asked; see apply
	source    Source
	requested string // Directory the pane asked for
	path      string // Directory listed: requested, or an ancestor if it was gone (see climb)
	dirID     fileID // Identity of path, if the source tells
	realDir   string // Real path of path, the same before and after it was listed (realDirSource)
	files     []file
	listed    bool  // The directory itself was read, even if some of its entries were not (err)
	err       error // Why the directory, or some of its entries, could not be read
	// complete: the directory listed was read in full, every entry of it. Unlike err, it
	// is not about the free space or the climb up from a directory that is gone.
	complete bool
	// keepShown: the directory could not be read for its source's connection (a remote
	// server that timed out), not for the directory: a reload keeps what it showed.
	keepShown bool
	focusPath string
	sort      sortSpec // The order files are in
	free      int64    // Bytes free on path's filesystem, if freeKnown
	freeKnown bool     // The source is a spaceReporter and said
	keepGit   bool     // A reload that uses the cached git status; see watchDueMsg
	// From historyCmd: histMove says the listing is of history entry histIndex, which the pane
	// moves to rather than pushing; histGone are the entries skipped on the way, being gone.
	histMove  bool
	histIndex int
	histGone  []string
	// byPlugin: the listing is a plugin's goto, which installs only under its rules (see
	// pluginGoto in plugin_reply.go).
	byPlugin *pluginGoto
}

// apply installs the listing in its pane if it is the last one the pane asked for, or a
// listing of where the pane is now that is newer than the one it shows. So a slow listing
// of a directory the user already left never takes the pane back there, and a reload is
// not lost to a navigation that then fails. Every error is reported, installed or not.
func (msg directoryLoadedMsg) apply(m *model) tea.Cmd {
	errs := []error{msg.err}
	if s, ok := msg.source.(*sftpSource); ok && errors.Is(msg.err, errSSHNeedsTerminal) {
		// Connecting again needs a login (the control master went): offer it, not an error.
		m.offerSFTPLogin(msg.paneID, s.conn.target, msg.requested, msg.err)
		errs = nil
	}
	if held, cmd := m.heldGoto(msg); held {
		return cmd // Nothing moves: see pluginGoto
	}
	var landed *pane // Moved by a plugin's goto
	var cmds []tea.Cmd
	installed := false
	panes := m.panes()
	for _, p := range append(panes[:], m.hiddenTab(msg.paneID)) {
		if p == nil || p.id != msg.paneID {
			continue
		}
		shownTab := m.isShown(p) // A hidden tab only takes the listing; see tabs.go
		latest := msg.seq == p.loadSeq
		if latest {
			p.pending = 0
		}
		ofHere := msg.source == p.source && msg.requested == p.path && msg.seq > p.shownSeq
		if !latest && !ofHere {
			continue
		}
		dir := p.path // Where the selection was, before the listing may move the pane
		reload := msg.source == p.source && msg.path == p.path
		from, first, focus := p.source, p.shownSeq < 0, ""
		if f, ok := p.cursorFile(); ok && !f.IsParent {
			focus = f.Name
		}
		shown, deselected, replaced := p.applyListing(msg)
		if !shown && latest {
			p.history = p.history.without(msg.histGone) // Back found nothing left; see historyCmd
		}
		if shown {
			cmds = append(cmds, m.recordVisit(p, msg, from, dir, focus, first))
			p.shownSeq = msg.seq
			if msg.byPlugin != nil {
				landed = p
			}
		}
		if !shown && latest && shownTab && p.stale {
			// The listing showTab left to come failed: read where the tab is, or above it
			cmds = append(cmds, p.refreshCmd(""))
		} else if !shown && latest && msg.byPlugin != nil && msg.byPlugin.ran {
			cmds = append(cmds, m.rereadCmd(p)) // The goto failed: the pane was left out for it
		}
		if shown && shownTab {
			p.stale = false
			cmds = append(cmds, m.gitCmd(p, reload && !msg.keepGit), m.listedHeadsCmd(p, msg.keepGit))
			installed = true
			if note := p.hiddenFocus(msg.focusPath); note != "" {
				cmds = append(cmds, m.notify(note)) // A new folder, say, that the filter hides
			}
			cmds = append(cmds, p.sizeNext()) // The folder being counted may have gone
		}
		switch {
		case replaced:
			errs = append(errs, fmt.Errorf("%s is now a different directory; the cursor went to the top and the selection was dropped", dir))
		case deselected == 1:
			errs = append(errs, fmt.Errorf("1 selected file in %s changed on disk or is gone, and was deselected", dir))
		case deselected > 1:
			errs = append(errs, fmt.Errorf("%d selected files in %s changed on disk or are gone, and were deselected", deselected, dir))
		}
	}
	if installed {
		cmds = append(cmds, m.retargetWatch()) // The pane may be elsewhere now
		m.closeStaleFilters()
	}
	cmds = append(cmds, m.reportError(errors.Join(errs...)))
	if landed != nil {
		m.landed(msg.byPlugin, landed) // Last: see pluginGuarded
	}
	return tea.Batch(cmds...)
}

// loadDirectoryCmd lists dir of src for the pane: its own location to reload, another one
// to navigate. The pane moves there only once the listing succeeds (see applyListing), and
// only if it asks for no other listing in the meantime: each request is numbered.
func (p *pane) loadDirectoryCmd(src Source, dir, focusPath string) tea.Cmd {
	p.ask(src, dir)
	return p.listCmd(p.loadSeq, src, dir, focusPath, false)
}

// ask numbers a new request of the pane, for the listing of dir of src. Every listing the
// pane is given goes through it, so that leaving is right.
func (p *pane) ask(src Source, dir string) {
	p.loadSeq++
	p.pending, p.pendingSrc, p.pendingDir = p.loadSeq, src, dir
}

// leaving reports whether the pane is on its way to another folder than the one it shows: a
// listing of it is asked for and has not come.
func (p *pane) leaving() bool {
	return p.pending != 0 && (p.pendingSrc != p.source || p.pendingDir != p.path)
}

// reloadCmd lists the pane's own directory again, with the cursor on focusPath if given,
// or else on the entry it is on now (see applyListing).
func (p *pane) reloadCmd(focusPath string) tea.Cmd {
	return p.loadDirectoryCmd(p.source, p.path, focusPath)
}

// refreshCmd is reloadCmd after an operation that may have removed the pane's directory:
// if it is gone, the pane goes to its nearest ancestor that is still there.
func (p *pane) refreshCmd(focusPath string) tea.Cmd {
	p.ask(p.source, p.path)
	return p.listCmd(p.loadSeq, p.source, p.path, focusPath, true)
}

// initialLoadCmd is the pane's first listing, from Init, which cannot number a request: it
// takes the number the pane starts with, so any later request supersedes it.
func (p pane) initialLoadCmd() tea.Cmd {
	return p.listCmd(p.loadSeq, p.source, p.path, "", false)
}

// listCmd lists dir of src as the pane's request number seq. With climb, a directory that
// does not exist gives way to its nearest listable ancestor, with the cursor on the way
// back down; if there is none, the failed listing stands.
func (p pane) listCmd(seq int, src Source, dir, focusPath string, climb bool) tea.Cmd {
	id, spec := p.id, p.sort
	return func() tea.Msg {
		msg := directoryLoadedMsg{paneID: id, seq: seq, source: src, requested: dir, path: dir, focusPath: focusPath, sort: spec}
		var listedID fileID // The identity of the folder read, if the source tells it
		msg.files, msg.listed, msg.realDir, listedID, msg.err = listReal(src, dir, spec)
		msg.complete = msg.listed && msg.err == nil
		if _, remote := src.(*sftpSource); remote && !msg.listed && transportError(msg.err) {
			msg.keepShown = true
		}
		for at := dir; climb && !msg.listed && errors.Is(msg.err, fs.ErrNotExist); {
			parent, ok := src.Parent(at)
			if !ok {
				break
			}
			files, listed, real, id, err := listReal(src, parent, spec)
			if listed {
				listedID = id
				gone := fmt.Errorf("%s is gone, so the pane went up to %s", dir, parent)
				msg.path, msg.files, msg.listed, msg.err, msg.focusPath = parent, files, true, errors.Join(gone, err), at
				msg.realDir = real
				msg.complete = err == nil
				break
			}
			at = parent
		}
		if s, ok := src.(dirIdentifier); ok && msg.listed {
			msg.dirID = s.DirID(msg.path) // Only to recognise the directory under another path
			if listedID.known() {
				// The folder whose entries these are. If the path leads to another one now,
				// it was swapped while it was read: the listing is of the old one, under
				// its own identity, so no operation takes it for the new one.
				if !listedID.same(msg.dirID) {
					msg.complete = false
					msg.err = errors.Join(msg.err, fmt.Errorf("%s changed while it was listed; Ctrl+R lists it again", msg.path))
				}
				msg.dirID = listedID
			}
		}
		if s, ok := src.(spaceReporter); ok && msg.listed {
			free, err := s.FreeSpace(msg.path)
			msg.free, msg.freeKnown = free, err == nil
			if err != nil && !quietSpaceError(err) {
				msg.err = errors.Join(msg.err, err)
			}
		}
		return msg
	}
}

// listDir lists dir of src the way a pane shows it: "..", if dir has a parent, then the
// entries in the order of spec (see sortFiles). listed is false when the directory
// could not be read at all; the listing then still has "..", so a pane is never stranded
// without a way up. With listed true, err reports the entries that could not be read.
func listDir(src Source, dir string, spec sortSpec) (files []file, listed bool, err error) {
	return listDirAs(src, dir, dir, spec)
}

// listReal is listDir, and for a realDirSource the real folder dir leads to (REALPATH),
// which is what it lists, under dir's name, so that what is shown is what the pane records
// (realDir) and operations act in. real is "" unless dir led there before and after the
// listing; when it did not, the listing still stands, with a note. A connection's failure
// on the first REALPATH is the result at once, not listed (the pane keeps what it shows);
// any other error of it, or of the second, is said with the listing.
// For an identifiedLister, id is the identity of the folder read (see listCmd).
func listReal(src Source, dir string, spec sortSpec) (files []file, listed bool, real string, id fileID, err error) {
	rd, ok := src.(realDirSource)
	if !ok {
		files, listed, id, err = listDirID(src, dir, dir, spec)
		return files, listed, "", id, err
	}
	before, berr := rd.RealDir(dir)
	if berr != nil {
		if transportError(berr) {
			return nil, false, "", fileID{}, berr
		}
		files, listed, err = listDir(src, dir, spec) // Gone, say: the listing says so
		if listed {
			err = errors.Join(err, berr)
		}
		return files, listed, "", fileID{}, err
	}
	files, listed, err = listDirAs(src, before, dir, spec)
	if !listed {
		return files, false, "", fileID{}, err
	}
	after, aerr := rd.RealDir(dir)
	if aerr == nil && after == before {
		return files, true, before, fileID{}, err
	}
	return files, true, "", fileID{}, errors.Join(err, aerr, fmt.Errorf("%s changed while it was listed; Ctrl+R lists it again", dir))
}

// listDirAs is listDir of the directory real of src, shown as dir: its entries' paths are
// dir's, and ".." is dir's parent (real is where dir led when it was resolved: see
// realDirSource).
func listDirAs(src Source, real, dir string, spec sortSpec) (files []file, listed bool, err error) {
	files, listed, _, err = listDirID(src, real, dir, spec)
	return files, listed, err
}

// listDirID is listDirAs, and for an identifiedLister the identity of the folder it read
// (zero otherwise).
func listDirID(src Source, real, dir string, spec sortSpec) (files []file, listed bool, id fileID, err error) {
	if il, ok := src.(identifiedLister); ok {
		files, id, err = il.ListID(real)
	} else {
		files, err = src.List(real)
	}
	if real != dir {
		for i := range files {
			files[i].Path = filepath.Join(dir, files[i].Name)
		}
	}
	var note listNote
	listed = err == nil || len(files) > 0 || errors.As(err, &note)
	parent, hasParent := src.Parent(dir)
	if !hasParent {
		return sortFiles(files, spec), listed, id, err
	}
	files = sortFilesAfter(files, spec, 1) // Room for ".." in front
	dotdot := file{Name: "..", Path: parent, IsDir: true, IsParent: true, Mode: os.ModeDir}
	if s, ok := src.(statSource); ok {
		// The time and mode are only shown: without them the status bar shows neither.
		if info, err := s.Stat(parent); err == nil {
			dotdot.ModTime, dotdot.Mode, dotdot.Owner = info.ModTime(), info.Mode(), ownerOf(info)
		}
	}
	files[0] = dotdot
	return files, listed, id, err
}

// applyListing installs a listing from loadDirectoryCmd and reports whether it did, and
// how many selected entries it deselected because they changed on disk. A listing of another location moves the pane there; if loading it failed, the pane stays
// where it was with its old listing. A failed reload of the pane's own directory still
// carries "..", so there is a way out.
//
// The cursor goes to focusPath if it is given and listed. Otherwise a reload keeps it on
// the entry it was on, wherever that entry moved, or at the same place if it is gone; a
// new location starts at the top.
//
// The selection is dropped on a move to another location (as in mc and Total Commander,
// and since the paths of another source are not this one's), and when the directory can
// no longer be read. A reload keeps only the selected entries that are still the same
// files (see fileID), and counts the others: a file replaced under the same name is not
// selected any more. The listing can be out of date by the time an operation runs, so the
// operations check each file again right before they act on it (see unchanged). When
// nothing selected is left, selectionLost is set, so that the cursor's entry does not
// silently become the target in its place.
//
// A listing of the pane's own path whose directory has another identity (replaced, by a
// symlink to elsewhere or a new directory, or a mount over it) is a new location: the
// cursor goes to the top and the selection is dropped, since an entry of the same name is
// another file. replaced reports it.
func (p *pane) applyListing(msg directoryLoadedMsg) (installed bool, deselected int, replaced bool) {
	focus := msg.focusPath
	at, _ := p.cursorFile()
	defer func() {
		if installed {
			p.keepSearch(at.Path) // A search for an entry no longer under the cursor ends
		}
	}()
	replaced = msg.source == p.source && msg.path == p.path && msg.listed &&
		msg.dirID.known() && p.dirID.known() && !msg.dirID.same(p.dirID)
	switch {
	case replaced:
		p.dropSizes()
		p.selectionLost = len(p.selected) > 0
		p.selected = make(map[string]fileID)
		p.git, p.gitRoot, p.gitMarks = nil, "", nil
		p.heads = nil
		p.cursor, p.viewportY, focus = 0, 0, ""
		p.filter.Reset()
		p.filter.Blur() // Its modal closes; see closeStaleFilters
	case msg.source != p.source || msg.path != p.path:
		if !msg.listed {
			return false, 0, false
		}
		p.selected = make(map[string]fileID)
		p.selectionLost = false
		p.dropSizes() // Folders of another directory: their walk ends
		// The header keeps the branch while the pane stays in its repository, until the
		// status of the new directory comes; the marks were the old directory's.
		if p.gitRoot != "" && (msg.source != p.source || !insideDir(msg.path, p.gitRoot)) {
			p.git, p.gitRoot = nil, ""
		}
		p.gitMarks = nil
		p.heads = nil // The folders of another directory
		if _, nested := msg.source.(nestedSource); nested && isLocal(p.source) {
			p.back = p.path // Where leaving it comes back to
		}
		p.source, p.path = msg.source, msg.path
		p.cursor = 0
		p.viewportY = 0
		p.filter.Reset() // A filter is for the directory it was typed in, as in mc
		p.filter.Blur()  // Its modal closes; see closeStaleFilters
	case !msg.listed && msg.keepShown: // The connection failed, not the folder: the listing stands
		return false, 0, false
	case !msg.listed:
		p.selectionLost = p.selectionLost || len(p.selected) > 0
		p.selected = make(map[string]fileID)
		p.dropSizes()
	default:
		if f, ok := p.cursorFile(); ok && focus == "" {
			focus = f.Path
		}
	}
	p.all = msg.files
	p.complete = msg.complete
	if msg.sort != p.sort { // Sorted again since it was asked for
		p.all = sortFiles(p.all, p.sort)
	}
	p.files = p.visible(p.all)
	p.countItems()
	p.dirID = msg.dirID
	p.realDir = msg.realDir
	p.free, p.freeKnown = msg.free, msg.freeKnown
	p.keepSizes() // Only the folders that are still the ones counted keep their sizes
	if len(p.selected) > 0 {
		listed := make(map[string]file, len(p.all))
		for _, f := range p.all {
			listed[f.Path] = f
		}
		kept := make(map[string]fileID, len(p.selected))
		for path, id := range p.selected {
			if f, ok := listed[path]; ok && !f.IsParent && id.stillIs(f.ID) {
				kept[path] = id
			}
		}
		deselected = len(p.selected) - len(kept)
		p.selected = kept // A new map: an older model may share the old one
		if len(kept) == 0 {
			p.selectionLost = true
		}
	}
	if focus != "" {
		if i := slices.IndexFunc(p.files, func(f file) bool { return f.Path == focus }); i >= 0 {
			p.cursor = i
		}
	}
	p.cursor = clampIndex(p.cursor, len(p.files))
	p.viewportY = min(p.viewportY, p.cursor)
	p.followCursor()
	return true, deselected, replaced
}

// cursorFile is the entry under the cursor; ok is false in an empty listing.
func (p pane) cursorFile() (_ file, ok bool) {
	if p.cursor >= len(p.files) {
		return file{}, false
	}
	return p.files[p.cursor], true
}

// selectedFiles returns the selected entries, in listing order. ".." is never one of them.
func (p pane) selectedFiles() []file {
	var files []file
	for _, f := range p.files {
		if _, ok := p.selected[f.Path]; ok && !f.IsParent {
			files = append(files, f)
		}
	}
	return files
}

// targets returns the entries an operation acts on: the selection, or the entry under the
// cursor when nothing is selected. ".." is never a target, and neither is a selected entry
// the pane does not show (see hiddenSelected): when every selected entry is hidden, there
// are no targets, rather than the entry under the cursor the user never chose.
func (p pane) targets() []file {
	files := p.selectedFiles()
	if len(files) == 0 && p.hiddenSelected() > 0 {
		return nil
	}
	if f, ok := p.cursorFile(); ok && len(files) == 0 && !f.IsParent {
		files = []file{f}
	}
	return files
}

// hasTargets is len(p.targets()) > 0 || p.hiddenSelected() > 0 without making the list,
// for the key bar, which asks it for every action at every frame: a cursor on an entry
// always gives a target (the entry, the selection, or a hidden selection the action then
// refuses), and on ".." or nothing, a selected entry of the listing, shown or not, does.
func (p pane) hasTargets() bool {
	if f, ok := p.cursorFile(); ok && !f.IsParent {
		return true
	}
	if len(p.selected) == 0 {
		return false
	}
	for i := range p.all {
		if _, ok := p.selected[p.all[i].Path]; ok && !p.all[i].IsParent {
			return true
		}
	}
	return false
}

// paneKeys are the keys update moves around the pane with. The config cannot give them to
// an action, which would take them from the pane, until they are actions themselves.
var paneKeys = []string{"up", "down", "left", "right", "pgup", "pgdown", "home", "end", "enter", "esc", "backspace", "shift+up", "shift+down"}

// update handles the keys and pastes no action takes: navigation and quick search. A key
// that puts the cursor on another entry (a move, or a quick-search jump) ends a lost
// selection (see selectionLost): the user has then chosen the entry under the cursor. A
// key that leaves it where it was (Esc, Home at the top, Right in Full mode) does not.
func (p pane) update(msg tea.Msg) (pane, tea.Cmd) {
	before, _ := p.cursorFile()
	p, cmd := p.handle(msg)
	if after, _ := p.cursorFile(); after.Path != before.Path {
		p.selectionLost = false
	}
	return p, cmd
}

// handle is update without its care for selectionLost.
func (p pane) handle(msg tea.Msg) (pane, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		if k := msg.String(); k != "shift+up" && k != "shift+down" {
			p.ranging = rangeNone // Any other key ends a Shift range
		}
		switch msg.String() {
		case "shift+up", "shift+down": // Select or deselect a range; see rangeStep
			p.stopSearch() // Clear search on navigation
			if msg.String() == "shift+up" {
				p.rangeStep(-1)
			} else {
				p.rangeStep(1)
			}
		case "home":
			p.cursor = 0
		case "end":
			p.cursor = max(len(p.files)-1, 0)
		case "up":
			p.stopSearch() // Clear search on navigation
			p.cursorBy(-1)
		case "down":
			p.stopSearch() // Clear search on navigation
			p.cursorBy(1)
		case "left", "right": // A column over, in Brief mode; nothing in Full mode
			if p.mode == listingBrief {
				p.stopSearch() // Clear search on navigation
				step := max(p.listRows(), 1)
				if msg.String() == "left" {
					step = -step
				}
				p.cursor = clampIndex(p.cursor+step, len(p.files))
			}
		case "pgup":
			p.stopSearch() // Clear search on navigation
			p.cursorBy(-p.pageSize())
		case "pgdown":
			p.stopSearch() // Clear search on navigation
			p.cursorBy(p.pageSize())
		case "enter":
			p.stopSearch() // Clear search on navigation
			// Numbers the request in p before p is returned; TestEnterInstallsTheListing
			if cmd := p.openCursor(); cmd != nil {
				return p, cmd
			}
		case "esc": // Clears the search, else the filter, else stops a find, else leaves the trash
			s, finding := p.source.(*searchSource)
			switch {
			case p.typing():
				p.stopSearch()
			case p.filter.Value() != "":
				p.clearFilter()
			case finding && s.running():
				s.stop() // Its results stay; the next Esc leaves them
			case p.leaves():
				cmd := p.leaveCmd()
				return p, cmd
			}
		case "backspace":
			if p.search.Value() != "" {
				p = p.quickSearch(msg)
			} else if p.searching { // An empty search opened by quick_search closes
				p.searching = false
			} else if p.leaves() {
				cmd := p.leaveCmd()
				return p, cmd
			}
		default:
			if msg.Text != "" { // A typed character, in any script
				p = p.quickSearch(msg)
			}
		}
	case tea.PasteMsg:
		p.ranging = rangeNone
		p = p.quickSearch(oneLinePaste(msg))
	}

	p.followCursor()
	return p, nil
}

// cursorBy moves the cursor n entries, down for n > 0, and stops at the first and the
// last entry.
func (p *pane) cursorBy(n int) {
	p.cursor = clampIndex(p.cursor+n, len(p.files))
}

// openCursor is Enter on the entry under the cursor: a folder (or "..") is listed, a
// search result is shown in its folder, a file is opened (openFileCmd). Nil with no entry.
func (p *pane) openCursor() tea.Cmd {
	f, ok := p.cursorFile()
	if !ok {
		return nil
	}
	switch {
	case f.IsParent && p.leaves():
		return p.leaveCmd()
	case isSearch(p.source) && !f.IsParent: // A result: go to it, in its folder
		return p.loadDirectoryCmd(localFS{}, filepath.Dir(f.Path), f.Path)
	case f.IsParent: // Back up with the cursor on the directory we leave
		return p.loadDirectoryCmd(p.source, f.Path, p.path)
	case f.IsDir:
		return p.loadDirectoryCmd(p.source, f.Path, "")
	default:
		return openFileCmd(p.id, p.source, p.path, f)
	}
}

// leaves reports whether the pane is at the top of a nestedSource, which Esc, Backspace and
// ".." leave.
func (p pane) leaves() bool {
	n, ok := p.source.(nestedSource)
	if !ok {
		return false
	}
	_, _, _, ok = n.Leave(p.path)
	return ok
}

// leaveCmd takes the pane out of the nestedSource it is at the top of, back to where it was
// entered from: the outer source's directory Leave names, with the cursor on its focus,
// else the local directory pane.back; nil if it is not at such a top.
func (p *pane) leaveCmd() tea.Cmd {
	n, ok := p.source.(nestedSource)
	if !ok {
		return nil
	}
	out, outDir, focus, ok := n.Leave(p.path)
	if !ok {
		return nil
	}
	if outDir == "" {
		outDir, focus = p.backDir(), ""
	}
	// Where it was entered from may be gone since: then its nearest ancestor that is left.
	p.ask(out, outDir)
	return p.listCmd(p.loadSeq, out, outDir, focus, true)
}

// goParent is the parent action: the active pane goes up a folder with the cursor on the
// one it leaves, as Enter on ".." does, or leaves the nestedSource it is at the top of.
func (m *model) goParent() tea.Cmd {
	p := m.activePane()
	if p.leaves() {
		return p.leaveCmd()
	}
	up, ok := p.source.Parent(p.path)
	if !ok {
		return nil
	}
	return p.loadDirectoryCmd(p.source, up, p.path)
}

// startSearch is the quick_search action: the active pane's quick search opens empty and
// takes the keys that type, those of actions too (see runKey), until it ends. With the side
// panel holding the keyboard, the keyboard goes back to the pane first.
func (m *model) startSearch() tea.Cmd {
	m.panel.focused = false // The keys typed next are for the pane, not the side panel
	m.activePane().searching = true
	return nil
}

// backDir is the local directory leaving the pane's nestedSource goes to: pane.back, else
// the home directory (the pane never was on the local filesystem), else "/".
func (p *pane) backDir() string {
	back := p.back
	if back == "" {
		back, _ = os.UserHomeDir()
	}
	if back == "" {
		back = "/"
	}
	return back
}

// pageSize is how many entries the pane shows at once: its rows, times its columns in
// Brief mode.
func (p pane) pageSize() int {
	return p.listRows() * p.briefColumns()
}

// followCursor scrolls the listing so that the cursor is in view: by rows in Full mode,
// and by whole columns in Brief mode, where the first entry shown always heads a column.
func (p *pane) followCursor() {
	rows := max(p.listRows(), 1)
	if cols := p.briefColumns(); p.mode == listingBrief {
		top := p.viewportY / rows // In columns
		top = min(top, p.cursor/rows)
		top = max(top, p.cursor/rows-cols+1)
		p.viewportY = top * rows
		return
	}
	if p.cursor < p.viewportY {
		p.viewportY = p.cursor
	}
	if p.cursor >= p.viewportY+rows {
		p.viewportY = p.cursor - rows + 1
	}
}

// toggleMode switches the pane between Full and Brief mode.
func (p *pane) toggleMode() {
	if p.mode == listingFull {
		p.mode = listingBrief
	} else {
		p.mode = listingFull
	}
	p.followCursor()
}

// toggleSelection selects the entry under the cursor, or deselects it, and moves the cursor
// down. ".." is never selected, but the cursor still moves past it.
func (p *pane) toggleSelection() {
	p.selectionLost = false
	f, ok := p.cursorFile()
	if !ok {
		return
	}
	if !f.IsParent {
		if _, ok := p.selected[f.Path]; ok {
			delete(p.selected, f.Path)
		} else {
			p.selected[f.Path] = f.ID
		}
	}
	if p.cursor < len(p.files)-1 {
		p.cursor++
	}
	p.followCursor()
}

// quickSearch edits the quick-search query with msg (a typed character, Backspace or a
// paste) and moves the cursor to the first entry whose name starts with the query, or else
// to the first one that contains its characters in order.
func (p pane) quickSearch(msg tea.Msg) pane {
	// The query's cursor is never drawn, so the command that would make it blink is dropped.
	p.search, _ = p.search.Update(msg)
	query := strings.ToLower(p.search.Value())
	if query == "" {
		return p
	}
	if i := slices.IndexFunc(p.files, func(f file) bool { return strings.HasPrefix(strings.ToLower(f.shownName()), query) }); i >= 0 {
		p.cursor = i
	} else if i := slices.IndexFunc(p.files, func(f file) bool { return fuzzyMatch(query, f.shownName()) }); i >= 0 {
		p.cursor = i
	}
	return p
}
