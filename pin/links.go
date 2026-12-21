//go:build linux

package pin

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// publishConvenienceLinks republishes <Root>/<LinkDir>/<Name> into sel's directory
// and retracts every other link this manager owns there and every link it owns in
// FormerLinkDirs, so no link dangles once the old version is pruned.
// Non-authoritative: every failure only warns.
// Link directories are commonly co-owned, so only an empty slot or this manager's
// own link is replaced or removed ([Manager.ownsLink]). Each link directory is
// judged before anything in it is read or changed ([Manager.openLinkDir]). A
// LinkDir that is absent once its publish failed has no former dir aliasing it.
func (m *Manager) publishConvenienceLinks(sel selection) {
	if m.cfg.LinkDir == "" && len(m.cfg.FormerLinkDirs) == 0 {
		return
	}
	root, err := os.OpenRoot(m.cfg.Root)
	if err != nil {
		m.log.Warn("failed to open the root to publish the convenience symlinks",
			"package", m.cfg.Name, "reason", osReason(err))
		return
	}
	defer root.Close()
	var linkDirInfo fs.FileInfo
	if m.cfg.LinkDir != "" {
		linkDirInfo = m.publishInLinkDir(root, sel)
		if linkDirInfo == nil && !absentIn(root, m.cfg.LinkDir) {
			if len(m.cfg.FormerLinkDirs) > 0 {
				m.log.Warn("not retracting the convenience symlinks in the former link dirs: the link dir was refused or could not be examined, so a former link dir that resolves to it cannot be told apart",
					"package", m.cfg.Name, "path", m.cfg.LinkDir)
			}
			return
		}
	}
	for _, dir := range m.cfg.FormerLinkDirs {
		m.retractFormerLinks(root, dir, linkDirInfo)
	}
}

// absentIn reports whether root's confined Lstat of name finds nothing there.
func absentIn(root *os.Root, name string) bool {
	_, err := root.Lstat(name)
	return errors.Is(err, fs.ErrNotExist)
}

// openLinkDir opens the link directory dir under root once the custody check
// passes it as it passes the versions directory: no other principal can change
// what its name reaches or plant a name in it an operator's shell resolves.
// Every link change goes through the returned handle; only the directory sync
// after one resolves the name again. With create set, a missing dir is created
// first, from a handle opened through root ([Manager.makeDir]).
func (m *Manager) openLinkDir(root *os.Root, dir string, create bool) (*os.Root, error) {
	path := filepath.Join(m.cfg.Root, dir)
	if create {
		within := func(ancestor string) (*os.Root, error) { return root.OpenRoot(m.rootRel(ancestor)) }
		if err := m.makeDir(path, within); err != nil {
			return nil, err
		}
	}
	if err := m.trust.CheckCustody(path, true); err != nil {
		return nil, err
	}
	return root.OpenRoot(dir)
}

// publishInLinkDir points the primary's link in LinkDir at sel and retracts the
// strays beside it. It returns the link dir's FileInfo, nil when the link dir
// could not be judged, opened or examined.
func (m *Manager) publishInLinkDir(root *os.Root, sel selection) fs.FileInfo {
	dir, err := m.openLinkDir(root, m.cfg.LinkDir, true)
	if err != nil {
		m.log.Warn("not publishing the convenience symlinks: the link dir could not be created, judged or opened",
			"package", m.cfg.Name, "path", m.cfg.LinkDir, "reason", osReason(err))
		return nil
	}
	defer dir.Close()
	info, err := dir.Stat(".")
	if err != nil {
		m.log.Warn("not publishing the convenience symlinks: the link dir could not be examined",
			"package", m.cfg.Name, "path", m.cfg.LinkDir, "reason", osReason(err))
		return nil
	}
	// Selection proved the primary is a self-contained executable.
	changed := m.publishLink(dir, m.primary, filepath.Join(sel.dir, m.primary))
	changed = m.retractOwnLinks(dir, m.cfg.LinkDir, true) || changed
	if !changed {
		return info
	}
	if err := m.syncDir(filepath.Join(m.cfg.Root, m.cfg.LinkDir)); err != nil {
		m.log.Warn("failed to sync the link dir after republishing the convenience symlinks",
			"package", m.cfg.Name, "path", m.cfg.LinkDir, "reason", osReason(err))
	}
	return info
}

// retractFormerLinks retracts every link this manager owns in the former link
// dir name, the primary's included, and every staged link a crash left there.
// A dir absent under root has nothing to retract, and one that resolves to the
// link dir linkDir describes is skipped.
func (m *Manager) retractFormerLinks(root *os.Root, name string, linkDir fs.FileInfo) {
	_, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var dir *os.Root
	if err == nil {
		dir, err = m.openLinkDir(root, name, false)
	}
	if err != nil {
		m.log.Warn("not retracting the convenience symlinks in a former link dir: it could not be judged or opened, so it may resolve to the link dir",
			"package", m.cfg.Name, "path", name, "reason", osReason(err))
		return
	}
	defer dir.Close()
	info, err := dir.Stat(".")
	switch {
	case err != nil:
		m.log.Warn("not retracting the convenience symlinks in a former link dir: it could not be examined, so it may resolve to the link dir",
			"package", m.cfg.Name, "path", name, "reason", osReason(err))
		return
	case linkDir != nil && os.SameFile(info, linkDir):
		m.log.Debug("not retracting the convenience symlinks in a former link dir that resolves to LinkDir",
			"package", m.cfg.Name, "path", name)
		return
	}
	if !m.retractOwnLinks(dir, name, false) {
		return
	}
	if err := m.syncDir(filepath.Join(m.cfg.Root, name)); err != nil {
		m.log.Warn("failed to sync a former link dir after retracting its convenience symlinks",
			"package", m.cfg.Name, "path", name, "reason", osReason(err))
	}
}

// publishLink points the link dir's entry name at target and reports whether it
// changed the directory. An entry this manager does not own, at the link's name
// or at its staging name, is left as it is, and so is one that could not be
// examined.
func (m *Manager) publishLink(dir *os.Root, name, target string) bool {
	link := filepath.Join(m.cfg.LinkDir, name)
	if !m.slotWritable(dir, name, name, false) {
		return false
	}
	staged := stagedLinkName(name)
	if !m.slotWritable(dir, staged, name, true) {
		return false
	}
	// The TARGET is deliberately not root-relative. os.Root resolves the name being
	// created, never the text a symlink is given, and the text has to stay the
	// absolute version-directory path an operator's shell will resolve.
	if err := dir.Symlink(target, staged); err != nil {
		m.log.Warn("failed to stage a convenience symlink",
			"package", m.cfg.Name, "path", filepath.Join(m.cfg.LinkDir, staged), "reason", osReason(err))
		return false
	}
	if err := m.rename(dir, staged, name); err != nil {
		_ = dir.Remove(staged)
		m.log.Warn("failed to publish a convenience symlink; the link keeps its previous target or stays absent, the primary path is unaffected",
			"package", m.cfg.Name, "path", link, "reason", osReason(err))
		return false
	}
	m.log.Debug("published a convenience symlink",
		"package", m.cfg.Name, "path", link, "target", m.rootRel(target))
	return true
}

// slotWritable reports whether this manager may write its link for artifact at
// the link dir's entry: the slot is free, or holds this manager's own link, which
// removeOwn removes first (the staging name, where a symlink cannot be created
// over an entry). It warns when it may not.
func (m *Manager) slotWritable(dir *os.Root, entry, artifact string, removeOwn bool) bool {
	path := filepath.Join(m.cfg.LinkDir, entry)
	free, own, err := m.linkSlot(dir, entry, artifact)
	switch {
	case err != nil:
		m.log.Warn("not publishing a convenience symlink: an entry at its name could not be examined",
			"package", m.cfg.Name, "path", path, "reason", osReason(err))
		return false
	case !free && !own:
		m.log.Warn("not publishing a convenience symlink: another owner of the link dir holds an entry at its name",
			"package", m.cfg.Name, "path", path)
		return false
	case own && removeOwn:
		if err := dir.Remove(entry); err != nil {
			m.log.Warn("not publishing a convenience symlink: its stale staged link could not be removed",
				"package", m.cfg.Name, "path", path, "reason", osReason(err))
			return false
		}
	}
	return true
}

// retractOwnLinks retracts every link this manager owns in dir, the link dir
// named name under Root, and every staged link a crash left there, sparing the
// primary's own link when keepPrimary is set, and reports whether it changed
// dir. Ownership is read off each entry rather than the configuration: a link an
// earlier installer published for a sidecar the release has since dropped would
// dangle once retention prunes its version. A listing failure only warns.
func (m *Manager) retractOwnLinks(dir *os.Root, name string, keepPrimary bool) bool {
	entries, err := listDir(dir)
	if err != nil {
		m.log.Warn("failed to list a link dir to retract stale convenience symlinks",
			"package", m.cfg.Name, "path", name, "reason", osReason(err))
		return false
	}
	changed := false
	for _, e := range entries {
		if e.Type()&fs.ModeSymlink == 0 {
			continue
		}
		// publishLink renames or removes its staged link before returning, so one found
		// here is a remnant of a crash or of a failed removal, whatever its artifact's
		// status.
		artifact, staged := stagedLinkArtifact(e.Name())
		if keepPrimary && !staged && artifact == m.primary {
			continue
		}
		changed = m.retractLink(dir, name, e.Name(), artifact) || changed
	}
	return changed
}

// listDir lists the directory dir is a handle on.
func listDir(dir *os.Root) ([]fs.DirEntry, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

// stagedLinkSuffix ends the name [Manager.publishLink] stages a link under before
// renaming it into place.
const stagedLinkSuffix = ".newlink"

// stagedLinkName is the name the link for artifact is staged under. The dot prefix
// keeps it out of a plain listing.
func stagedLinkName(artifact string) string { return "." + artifact + stagedLinkSuffix }

// stagedLinkArtifact maps an entry name in a link dir to the artifact its link would
// carry, and reports whether the entry is a staged name from [stagedLinkName].
func stagedLinkArtifact(entry string) (artifact string, staged bool) {
	rest, dotted := strings.CutPrefix(entry, ".")
	if inner, ok := strings.CutSuffix(rest, stagedLinkSuffix); dotted && ok {
		return inner, true
	}
	return entry, false
}

// retractLink removes this manager's own link for artifact at the entry of dir,
// the link dir named name under Root, and reports whether it changed dir.
// Anything else at that name is left alone.
func (m *Manager) retractLink(dir *os.Root, name, entry, artifact string) bool {
	link := filepath.Join(name, entry)
	_, own, err := m.linkSlot(dir, entry, artifact)
	if err != nil {
		m.log.Warn("not retracting a convenience symlink: it could not be examined; it may dangle",
			"package", m.cfg.Name, "path", link, "reason", osReason(err))
		return false
	}
	if !own {
		return false
	}
	if err := dir.Remove(entry); err != nil {
		m.log.Warn("failed to retract a convenience symlink; it may dangle",
			"package", m.cfg.Name, "path", link, "reason", osReason(err))
		return false
	}
	m.log.Debug("retracted a convenience symlink",
		"package", m.cfg.Name, "path", link)
	return true
}

// linkSlot reports whether the entry of dir is free, and whether what is there is
// this manager's own link for artifact. Lstat, never Stat: a foreign symlink must
// be judged as itself, not as whatever it points at. A slot that cannot be read
// is an error, so a caller neither replaces nor retracts what it could not see.
func (m *Manager) linkSlot(dir *os.Root, entry, artifact string) (free, own bool, err error) {
	fi, err := dir.Lstat(entry)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true, false, nil
	case err != nil:
		return false, false, err
	case fi.Mode()&fs.ModeSymlink == 0:
		return false, false, nil
	}
	text, err := dir.Readlink(entry)
	if err != nil {
		return false, false, err
	}
	return false, m.ownsLink(artifact, text), nil
}

// ownsLink reports whether a symlink for artifact name with this text has the shape
// [Manager.publishConvenienceLinks] writes: the path of an artifact of that same name
// directly inside a directory of this installation root. The shape is the ownership
// record, so nothing else is persisted, and a dangling link into a pruned version is
// still recognised and so still retracted. The test runs on the cleaned text, since
// filepath.Base and filepath.Dir skip a trailing separator rather than a component,
// and refuses a ".." element, which resolves through a symlinked directory to
// somewhere other than its lexical meaning.
func (m *Manager) ownsLink(name, text string) bool {
	if slices.Contains(strings.Split(text, string(filepath.Separator)), "..") {
		return false
	}
	clean := filepath.Clean(text)
	return filepath.Base(clean) == name && filepath.Dir(filepath.Dir(clean)) == m.versionsDir
}
