package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// Links (palette only): a symlink, a relative symlink or a hard link in the other pane's
// folder to each target of the active pane, under the target's name, which can be edited
// when there is one target.
//
// Plan. checkLinks, pure, refuses what can never be linked before anything is touched:
// "..", a folder for a hard link (a folder has no hard links; a symlink to one is linked
// itself), a name that is not one entry of a folder (checkFileName), and two links of one
// batch with the same name.
//
// Execute. A job opens both folders only if they are still the ones the panes listed
// (listedDir), so a folder or a link put at either path since is never written in. Each
// target is checked to be the entry listed (stillUnchanged) right before it is linked. A
// link is made relative to the destination's descriptor, symlinkat or linkat, which never
// replace anything and never follow a symlink at the new name: a name that is taken is
// refused (errNameTaken) and nothing there changes. A hard link is made only within one
// filesystem (the target and the destination on the same device; refused with
// errOtherDevice otherwise, as linkat's EXDEV is, which a bind mount of the same
// filesystem gives too), and with linkat without AT_SYMLINK_FOLLOW, so a symlink is linked
// itself.
//
// A relative symlink's text is the path from the destination folder to the target, both
// with their symlinks resolved (relativeTarget), since ".." in a link goes up from where
// the link really is. After it is made, a symlink is followed and must lead where the
// target leads, and a hard link must be the target (device and inode); if not (a bug, or
// a folder swapped meanwhile), the link just made is removed again and the target is a
// line of the error. A target that cannot be followed (a broken link) is linked without
// that check.
//
// What a failed or cancelled job leaves: each link is made whole or not at all (one
// symlinkat or linkat); the links made before stay, and are named in the undo entry.
//
// Undo removes the links made, each only while it is still the link made: a symlink with
// the identity it had (device, inode, birth or change time), a hard link while it is
// still the target's inode and not its last name (so undo never removes the only name of
// a file), in the folder they were made in (openOrigin).

// linkKind is what Links makes.
type linkKind int

const (
	linkSymbolic linkKind = iota // A symlink holding the target's path as the pane shows it
	linkRelative                 // A symlink holding the path from the link's folder
	linkHard                     // A hard link, in the same filesystem
)

// title names the action, for errors and prompts.
func (k linkKind) title() string {
	switch k {
	case linkRelative:
		return "Relative symlink"
	case linkHard:
		return "Hard link"
	}
	return "Symlink"
}

// plural names what is made, for notices: "symlinks".
func (k linkKind) plural() string {
	if k == linkHard {
		return "hard links"
	}
	return "symlinks"
}

// errOtherDevice refuses a hard link across filesystems.
var errOtherDevice = errors.New("is on another filesystem than the folder of the link; a hard link can only be made within one filesystem: make a symlink instead")

// checkLinks returns an error unless each of files can be linked under the name of the
// same index, by what is known without looking at the disk.
func checkLinks(kind linkKind, files []file, names []string) error {
	title := kind.title()
	if len(files) == 0 || len(files) != len(names) {
		return fmt.Errorf("%s: nothing to link", title)
	}
	seen := make(map[string]bool, len(names))
	for i, f := range files {
		switch {
		case f.IsParent:
			return fmt.Errorf("%s: %s is the parent entry, which is never a target", title, f.Name)
		case kind == linkHard && f.IsDir && !f.IsSymlink:
			return fmt.Errorf("%s: %s is a folder, which cannot have hard links; make a symlink instead", title, f.Name)
		}
		if err := checkFileName(names[i]); err != nil {
			return fmt.Errorf("%s %s: %w", title, f.Name, err)
		}
		if seen[names[i]] {
			return fmt.Errorf("%s: more than one link would be called %s; take them one at a time", title, names[i])
		}
		seen[names[i]] = true
	}
	return nil
}

// relativeTarget is what a symlink in the folder linkDir holds to lead to target: the path
// from one to the other. Both must be absolute, with their symlinks resolved (a link's
// ".." goes up from the folder it really is in, not from the path it was reached by).
func relativeTarget(linkDir, target string) (string, error) {
	if !filepath.IsAbs(linkDir) || !filepath.IsAbs(target) {
		return "", fmt.Errorf("relative symlink: %s and %s must both be absolute", linkDir, target)
	}
	return filepath.Rel(filepath.Clean(linkDir), filepath.Clean(target))
}

// createdLink is a link a job made, for undo.
type createdLink struct {
	name string // In the folder of the undo entry
	id   fileID // What it was right after it was made
	hard bool
}

// linksMadeMsg is the result of a links job.
type linksMadeMsg struct {
	kind   linkKind
	source Source // The targets' folder
	dir    string
	dirID  fileID
	dest   string // The folder the links are in
	destID fileID
	// destLink reports that dest was a symlink to the folder, for undo (see openOrigin).
	destLink bool
	made     []createdLink
	total    int
	err      error
}

// apply reports the targets that failed, pushes the undo entry of the links made, and
// reloads the panes on either folder: the cursor goes to the first link made.
func (msg linksMadeMsg) apply(m *model) tea.Cmd {
	cmds := []tea.Cmd{m.reportError(msg.err)}
	if len(msg.made) > 0 {
		m.undo.push(linksUndo(msg.dest, msg.destID, msg.destLink, msg.made))
		text := fmt.Sprintf("Made %d %s in %s", len(msg.made), msg.kind.plural(), msg.dest)
		if len(msg.made) == 1 {
			what := "symlink"
			if msg.made[0].hard {
				what = "hard link"
			}
			text = fmt.Sprintf("Made the %s %s", what, filepath.Join(msg.dest, msg.made[0].name))
		}
		cmds = append(cmds, m.notify(text))
	}
	focus := ""
	if len(msg.made) > 0 {
		focus = filepath.Join(msg.dest, msg.made[0].name)
	}
	dests := m.panesShowing(localFS{}, msg.dest, msg.destID)
	for _, p := range m.panes() {
		switch {
		case slices.Contains(dests, p):
			cmds = append(cmds, p.refreshCmd(focus))
		case slices.Contains(m.panesShowing(msg.source, msg.dir, msg.dirID), p):
			cmds = append(cmds, p.refreshCmd("")) // A hard link changes the count of links
		}
	}
	return tea.Batch(cmds...)
}

// linkJob is the job that makes a link of kind in dest of dst, listed as destID, to each of
// files, entries of dir of src listed as dirID, under the name of the same index.
func linkJob(kind linkKind, src Source, dir string, dirID fileID, files []file, names []string, dst Source, dest string, destID fileID) jobSpec {
	paths := make([]string, 0, 2*len(files))
	for i, f := range files {
		paths = append(paths, f.Path, filepath.Join(dest, names[i]))
	}
	base := linksMadeMsg{kind: kind, source: src, dir: dir, dirID: dirID, dest: dest, destID: destID, total: len(files)}
	return jobSpec{
		kind:     jobLink,
		title:    fmt.Sprintf("%s to %s in %s", kind.title(), countItems(files), dest),
		dest:     dest,
		paths:    paths,
		undoWait: true,
		work: func(ctx context.Context, prog progress) (result, error) {
			msg := base
			msg.made, msg.destLink, msg.err = makeLinks(ctx, kind, src, dir, dirID, files, names, dst, dest, destID, prog)
			return msg, msg.err
		},
		skipped: func(err error) result { msg := base; msg.err = err; return msg },
	}
}

// makeLinks makes the links of linkJob: see the top of the file. It returns the links
// made, whether dest is a symlink to its folder, and one error line per target not linked.
func makeLinks(ctx context.Context, kind linkKind, src Source, dir string, dirID fileID, files []file, names []string, dst Source, dest string, destID fileID, prog progress) (made []createdLink, destLink bool, err error) {
	title := kind.title()
	if err := localOnly(title, src, dst); err != nil {
		return nil, false, err
	}
	if err := checkLinks(kind, files, names); err != nil {
		return nil, false, err
	}
	from, err := listedDir(dir, dirID)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", title, err)
	}
	defer from.close()
	to, err := listedDir(dest, destID)
	if err != nil {
		return nil, false, fmt.Errorf("%s: the folder of the links: %w", title, err)
	}
	defer to.close()
	// Only for undo: if dest cannot be looked at now, it counts as no link, and undo's
	// openOrigin then refuses a link there rather than follow it.
	if info, err := os.Lstat(dest); err == nil {
		destLink = info.Mode()&fs.ModeSymlink != 0
	}
	toSt, err := statxAt(to.fd(), "")
	if err != nil {
		return nil, false, fmt.Errorf("%s: %s: %w", title, dest, err)
	}
	var fromReal, toReal string
	if kind == linkRelative {
		if fromReal, err = filepath.EvalSymlinks(dir); err == nil {
			toReal, err = filepath.EvalSymlinks(dest)
		}
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", title, err)
		}
	}
	prog.start(0, int64(len(files)))
	var errs []error
	for i, f := range files {
		if prog.wait(ctx) != nil {
			errs = append(errs, cancelLine("%s cancelled: %d of %d not linked", title, len(files)-i, len(files)))
			break
		}
		prog.current(f.Name)
		st, err := statIn(from, f.Name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			err = errors.New("it is gone")
		case err == nil && f.ID.known() && !stillUnchanged(f.ID, statxID(st)):
			err = errors.New("it changed since it was listed; reload and try again")
		case err == nil && kind == linkHard:
			err = hardLink(from, f.Name, st, toSt, to, names[i])
		case err == nil:
			target := f.Path
			if kind == linkRelative {
				target, err = relativeTarget(toReal, filepath.Join(fromReal, f.Name))
			}
			if err == nil {
				err = symlinkTo(target, f.Path, to, names[i])
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", title, f.Name, err))
			continue
		}
		made = append(made, createdLink{name: names[i], id: idAt(to.fd(), names[i]), hard: kind == linkHard})
		prog.addFiles(1)
	}
	return made, destLink, errors.Join(errs...)
}

// takenErr is the error of a link refused because name is taken in d.
func takenErr(err error, name string) error {
	if errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("%s %w in the other pane's folder; nothing was replaced", name, errNameTaken)
	}
	return err
}

// hardLink makes name in the folder to (which is toSt) a hard link of the entry srcName of
// from, which was st, and checks that it is.
func hardLink(from *dirHandle, srcName string, st, toSt *unix.Statx_t, to *dirHandle, name string) error {
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		return errors.New("it is a folder, which cannot have hard links; make a symlink instead")
	}
	if st.Dev_major != toSt.Dev_major || st.Dev_minor != toSt.Dev_minor {
		return fmt.Errorf("it %w", errOtherDevice)
	}
	err := ignoringEINTR(func() error { return unix.Linkat(from.fd(), srcName, to.fd(), name, 0) })
	switch {
	case errors.Is(err, unix.EXDEV):
		return fmt.Errorf("it %w", errOtherDevice)
	case errors.Is(err, unix.EPERM):
		return fmt.Errorf("%w (the system lets only a file's owner, or a user who may read and write it, link it)", err)
	case err != nil:
		return takenErr(err, name)
	}
	now, err := statIn(to, name)
	if err != nil {
		return uncheckedErr(to, name, err)
	}
	if statxKey(now) == statxKey(st) {
		return nil
	}
	return removeWrongLink(from, srcName, to, name, now)
}

// uncheckedErr says that the link name of to was made but could not be checked.
func uncheckedErr(to *dirHandle, name string, err error) error {
	return fmt.Errorf("the link %s was made but could not be checked: %w; remove it by hand if wrong", to.join(name), err)
}

// removeWrongLink handles a hard link name of to, now there as now, that is not of the
// target looked at: another file took the target's name srcName in from meanwhile. The
// link is removed only while it is a link of the file now at srcName and not its only
// name, so that removing it loses nothing; else it is left for the user.
func removeWrongLink(from *dirHandle, srcName string, to *dirHandle, name string, now *unix.Statx_t) error {
	handIt := fmt.Errorf("it changed while it was being linked; %s may be a link of another file: remove it by hand", to.join(name))
	srcNow, err := statIn(from, srcName)
	if err != nil || now.Nlink < 2 || statxKey(srcNow) != statxKey(now) {
		return handIt
	}
	if err := removeIn(to, name, false); err != nil {
		return fmt.Errorf("%w (%w)", handIt, err)
	}
	return errors.New("it changed while it was being linked; no link was made")
}

// symlinkTo makes name in the folder to a symlink holding target, which must lead where
// path (the target's path as the pane shows it) leads; if it does not, it removes it again.
func symlinkTo(target, path string, to *dirHandle, name string) error {
	if err := ignoringEINTR(func() error { return unix.Symlinkat(target, to.fd(), name) }); err != nil {
		return takenErr(&fs.PathError{Op: "symlink", Path: to.join(name), Err: err}, name)
	}
	made, err := statIn(to, name)
	if err != nil {
		return uncheckedErr(to, name, err)
	}
	want, err := statx(path, true)
	if err != nil {
		return nil // The target leads nowhere (a broken link): nothing to compare with
	}
	var got unix.Statx_t
	err = ignoringEINTR(func() error {
		return unix.Statx(to.fd(), name, 0, unix.STATX_INO, &got)
	})
	if err == nil && statxKey(&got) == statxKey(want) {
		return nil
	}
	// The link leads elsewhere. Removed only while it is the link just made.
	if now, err := statIn(to, name); err != nil || statxKey(now) != statxKey(made) {
		return fmt.Errorf("the link %s does not lead to it; remove it by hand", to.join(name))
	}
	if err := removeIn(to, name, false); err != nil {
		return fmt.Errorf("the link %s does not lead to it, and could not be removed: %w", to.join(name), err)
	}
	return errors.New("the link would not lead to it; no link was made")
}

// linkTargets is the action that makes links of kind in the other pane's folder to the
// targets of the active pane: for one target it asks the name, for more whether to go on.
func (m *model) linkTargets(kind linkKind) tea.Cmd {
	p, dst := m.activePane(), m.inactivePane()
	title := kind.title()
	if err := localOnly(title, p.source, dst.source); err != nil {
		return m.reportError(err)
	}
	if err := p.checkSelection(title); err != nil {
		return m.reportError(err)
	}
	files := p.targets()
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.Name
	}
	if err := checkLinks(kind, files, names); err != nil {
		return m.reportError(err)
	}
	src, dir, dirID := p.source, p.path, p.dirID
	dstSrc, dest, destID := dst.source, dst.path, dst.dirID
	start := func(m *model, names []string) tea.Cmd {
		note := m.leftOutNote(title)
		m.activePane().deselect(files)
		return tea.Batch(note, m.startJob(linkJob(kind, src, dir, dirID, files, names, dstSrc, dest, destID)))
	}
	if len(files) > 1 {
		m.openModal(newConfirmModal(fmt.Sprintf("Make %d %s in %s?", len(files), kind.plural(), dest), func(m *model) tea.Cmd {
			return start(m, names)
		}))
		return nil
	}
	// As in Rename: the field shows the name made safe, and the name as offered is the
	// real one.
	f := files[0]
	shown := safeText(f.Name)
	prompt := fmt.Sprintf("%s in %s, named: ", title, safeText(dest))
	if shown != f.Name {
		prompt = fmt.Sprintf("%s in %s, named (? marks characters that cannot be shown): ", title, safeText(dest))
	}
	var ask func(value string) inputModal
	ask = func(value string) inputModal {
		in := newInputModal(prompt, func(m *model, typed string) tea.Cmd {
			name := typed
			if name == shown {
				name = f.Name
			}
			if err := checkLinks(kind, files, []string{name}); err != nil {
				m.openModal(ask(typed)) // Asked again, with the name as typed, to correct it
				return m.reportError(err)
			}
			return start(m, []string{name})
		})
		return in.withValue(value, len([]rune(value)))
	}
	m.openModal(ask(shown))
	return nil
}

// Undo.

// linksUndo is the undo entry of the links made in dest, which was destID (a symlink to
// it if destLink).
func linksUndo(dest string, destID fileID, destLink bool, made []createdLink) undoEntry {
	what := fmt.Sprintf("remove the link %s", filepath.Join(dest, made[0].name))
	if len(made) > 1 {
		what = fmt.Sprintf("remove the %d links made in %s", len(made), dest)
	}
	return undoEntry{kind: undoLink, what: what, folder: dest, folderID: destID, folderLink: destLink, links: slices.Clone(made)}
}

// removeLinksJob is the job that undoes links made in dir, which was id.
func removeLinksJob(dir string, id fileID, dirLink bool, links []createdLink, what string) jobSpec {
	paths := make([]string, len(links))
	for i, l := range links {
		paths[i] = filepath.Join(dir, l.name)
	}
	name := ""
	if len(links) == 1 {
		name = links[0].name
	}
	return jobSpec{
		kind:     jobDelete,
		title:    "Undo: " + what,
		dest:     dir,
		paths:    paths,
		undoWait: true,
		work: func(ctx context.Context, prog progress) (result, error) {
			msg := undoDoneMsg{total: len(links), name: name, verb: "removed"}
			msg.done, msg.err = removeLinks(ctx, dir, id, dirLink, links, prog)
			return msg, msg.err
		},
		skipped: func(err error) result { return undoDoneMsg{total: len(links), name: name, verb: "removed", err: err} },
	}
}

// removeLinks removes the links made in dir, each only while it is the link made: see the
// top of the file.
func removeLinks(ctx context.Context, dir string, id fileID, dirLink bool, links []createdLink, prog progress) (int, error) {
	d, err := openOrigin(dir, id, dirLink)
	if err != nil {
		return 0, fmt.Errorf("links not removed: %w", err)
	}
	defer d.close()
	done := 0
	var errs []error
	for i, l := range links {
		if prog.wait(ctx) != nil {
			errs = append(errs, cancelLine("undo cancelled: %d of %d links not removed", len(links)-i, len(links)))
			break
		}
		if err := removeLink(d, l); err != nil {
			errs = append(errs, fmt.Errorf("%s: not removed: %w", d.join(l.name), err))
			continue
		}
		done++
	}
	return done, errors.Join(errs...)
}

// removeLink removes the link l of the folder d while it is still the link made.
func removeLink(d *dirHandle, l createdLink) error {
	st, err := statxAt(d.fd(), l.name)
	if errors.Is(err, unix.ENOENT) {
		return errors.New("it is gone already")
	} else if err != nil {
		return err
	}
	now := statxID(st)
	switch {
	case !l.id.known():
		return errors.New("what was made could not be told at the time; it is kept")
	case l.hard && !l.id.same(now):
		return errors.New("it is no longer the hard link Twin made; it is kept")
	case l.hard && st.Nlink < 2:
		return errors.New("it is the file's last name now; it is kept")
	case !l.hard && (st.Mode&unix.S_IFMT != unix.S_IFLNK || !stillUnchanged(l.id, now)):
		return errors.New("it is no longer the symlink Twin made; it is kept")
	}
	return removeIn(d, l.name, false)
}
