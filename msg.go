package main

// Messages
type directoryLoadedMsg struct {
	paneID    int
	source    Source
	path      string // Directory of source that was loaded; the pane moves there only on success
	files     []file
	err       error
	focusPath string
}

type fileOpenedMsg struct {
	err error
}

type folderCreatedMsg struct {
	err        error
	folderPath string
}

type fileDeletedMsg struct {
	err error
}

type fileOperationMsg struct { // For copy/move
	err error
}

type transferPlannedMsg struct {
	plan     batchPlan
	src, dst Source // Where the files come from, and where they go
	destPath string
	move     bool
}

type previewReadyMsg struct {
	source  Source
	path    string // File read, so that a preview closed in the meantime ignores it
	content string
	err     error
}

type driveUnmountedMsg struct {
	err       error
	drivePath string
}

type toastExpiredMsg struct {
	id int
}

// configMsg reports a check of the config file. actions is nil when the file did not
// change, and also when it has a mistake: err says which, and the keys stay as they were.
type configMsg struct {
	stamp   fileStamp
	actions []action
	err     error
}

type stateSavedMsg struct {
	err error
}

// startErrorMsg carries what went wrong reading the config and the state at start.
type startErrorMsg struct {
	err error
}
