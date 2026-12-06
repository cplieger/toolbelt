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
// own link is replaced or removed ([Manager.ownsLink]). Every step goes through an
// [os.Root] on Root: with LinkDir a symlink out of Root, an unconfined publish was
// measured landing outside Root.
func (m *Manager) publishConvenienceLinks(sel selection) {
	if m.cfg.LinkDir == "" && len(m.cfg.FormerLinkDirs) == 0 {
		return
	}
	root, err := os.OpenRoot(m.cfg.Root)
	if err != nil {
		m.log.Warn("failed to open the root to publish the convenience symlinks",
			"package", m.cfg.Name, "root", m.cfg.Root, "error", err)
		return
	}
	defer root.Close()
	var linkDirInfo fs.FileInfo
	if m.cfg.LinkDir != "" {
		m.publishInLinkDir(root, sel)
		if fi, err := root.Stat(m.cfg.LinkDir); err == nil {
			linkDirInfo = fi
		}
	}
	for _, dir := range m.cfg.FormerLinkDirs {
		if aliasesDir(root, dir, linkDirInfo) {
			m.log.Debug("not retracting the convenience symlinks in a former link dir that resolves to LinkDir",
				"package", m.cfg.Name, "path", filepath.Join(m.cfg.Root, dir))
			continue
		}
		m.retractFormerLinks(root, dir)
	}
}

// aliasesDir reports whether dir resolves through root to the directory info
// describes. It catches the symlink spellings New's lexical check cannot see,
// where retracting dir would remove the primary's link just published in LinkDir.
func aliasesDir(root *os.Root, dir string, info fs.FileInfo) bool {
	if info == nil {
		return false
	}
	fi, err := root.Stat(dir)
	return err == nil && os.SameFile(fi, info)
}

// publishInLinkDir points the primary's link in LinkDir at sel and retracts the
// strays beside it.
func (m *Manager) publishInLinkDir(root *os.Root, sel selection) {
	linkDir := filepath.Join(m.cfg.Root, m.cfg.LinkDir)
	if err := root.MkdirAll(m.cfg.LinkDir, dirMode); err != nil {
		m.log.Warn("failed to create the link dir for the convenience symlinks",
			"package", m.cfg.Name, "path", linkDir, "error", err)
		return
	}
	// Selection proved the primary is a self-contained executable.
	changed := m.publishLink(root, m.primary, filepath.Join(sel.dir, m.primary))
	changed = m.retractStrayLinks(root) || changed
	if !changed {
		return
	}
	if err := m.fsync(linkDir); err != nil {
		m.log.Warn("failed to sync the link dir after republishing the convenience symlinks",
			"package", m.cfg.Name, "error", err)
	}
}

// retractFormerLinks retracts every link this manager owns in dir, the primary's
// included, and every staged link a crash left there. A missing dir has nothing
// to retract.
func (m *Manager) retractFormerLinks(root *os.Root, dir string) {
	changed, err := m.retractOwnLinks(root, dir, false)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	path := filepath.Join(m.cfg.Root, dir)
	if err != nil {
		m.log.Warn("failed to list a former link dir to retract its convenience symlinks",
			"package", m.cfg.Name, "path", path, "error", err)
		return
	}
	if !changed {
		return
	}
	if err := m.fsync(path); err != nil {
		m.log.Warn("failed to sync a former link dir after retracting its convenience symlinks",
			"package", m.cfg.Name, "path", path, "error", err)
	}
}

// publishLink points <LinkDir>/<name> at target and reports whether it changed the
// link directory. An entry this manager does not own is left as it is.
func (m *Manager) publishLink(root *os.Root, name, target string) bool {
	link := filepath.Join(m.cfg.LinkDir, name)
	if free, own := m.linkSlot(root, m.cfg.LinkDir, name, name); !free && !own {
		m.log.Warn("not publishing a convenience symlink: another owner of the link dir holds an entry at its name",
			"package", m.cfg.Name, "path", filepath.Join(m.cfg.Root, link))
		return false
	}
	tmp := filepath.Join(m.cfg.LinkDir, stagedLinkName(name))
	_ = root.Remove(tmp)
	// The TARGET is deliberately not root-relative. os.Root resolves the name being
	// created, never the text a symlink is given, and the text has to stay the
	// absolute version-directory path an operator's shell will resolve.
	if err := root.Symlink(target, tmp); err != nil {
		m.log.Warn("failed to stage a convenience symlink",
			"package", m.cfg.Name, "path", filepath.Join(m.cfg.Root, tmp), "error", err)
		return false
	}
	if err := m.rename(root, tmp, link); err != nil {
		_ = root.Remove(tmp)
		m.log.Warn("failed to publish a convenience symlink; the bare name will not resolve, the primary path is unaffected",
			"package", m.cfg.Name, "path", filepath.Join(m.cfg.Root, link), "error", err)
		return false
	}
	m.log.Debug("published a convenience symlink",
		"package", m.cfg.Name, "path", filepath.Join(m.cfg.Root, link), "target", target)
	return true
}

// retractStrayLinks retracts every link this manager owns in LinkDir under another
// name than the primary's, and every staged link a crash left, and reports whether it
// changed the link directory.
func (m *Manager) retractStrayLinks(root *os.Root) bool {
	changed, err := m.retractOwnLinks(root, m.cfg.LinkDir, true)
	if err != nil {
		m.log.Warn("failed to list the link dir to retract stale convenience symlinks",
			"package", m.cfg.Name, "path", filepath.Join(m.cfg.Root, m.cfg.LinkDir), "error", err)
	}
	return changed
}

// retractOwnLinks retracts every link this manager owns in dir and every staged link
// a crash left there, sparing the primary's own link when keepPrimary is set, and
// reports whether it changed dir. Ownership is read off each entry rather than the
// configuration: a link an earlier installer published for a sidecar the release has
// since dropped would dangle once retention prunes its version.
func (m *Manager) retractOwnLinks(root *os.Root, dir string, keepPrimary bool) (bool, error) {
	entries, err := listLinkDir(root, dir)
	if err != nil {
		return false, err
	}
	changed := false
	for _, e := range entries {
		if e.Type()&fs.ModeSymlink == 0 {
			continue
		}
		// publishLink renames or removes its staged link before returning, so one found
		// here is a crash remnant whatever its artifact's status.
		artifact, staged := stagedLinkArtifact(e.Name())
		if keepPrimary && !staged && artifact == m.primary {
			continue
		}
		changed = m.retractLink(root, dir, e.Name(), artifact) || changed
	}
	return changed, nil
}

// listLinkDir lists a link dir through root.Open rather than root.FS: io/fs accepts
// only fs.ValidPath names, which refuses spellings validation admits ("bin/", "./bin")
// and the other link operations resolve.
func listLinkDir(root *os.Root, dir string) ([]fs.DirEntry, error) {
	f, err := root.Open(dir)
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

// retractLink removes this manager's own link for artifact at <dir>/<entry> and
// reports whether it changed dir. Anything else at that name is left alone.
func (m *Manager) retractLink(root *os.Root, dir, entry, artifact string) bool {
	if _, own := m.linkSlot(root, dir, entry, artifact); !own {
		return false
	}
	link := filepath.Join(dir, entry)
	if err := root.Remove(link); err != nil {
		m.log.Warn("failed to retract a convenience symlink; it may dangle",
			"package", m.cfg.Name, "path", filepath.Join(m.cfg.Root, link), "error", err)
		return false
	}
	m.log.Debug("retracted a convenience symlink",
		"package", m.cfg.Name, "path", filepath.Join(m.cfg.Root, link))
	return true
}

// linkSlot reports whether <dir>/<entry> is free, and whether what is there is this
// manager's own link for artifact. Lstat, never Stat: a foreign symlink must be
// judged as itself, not as whatever it points at. A slot that cannot be read is
// neither.
func (m *Manager) linkSlot(root *os.Root, dir, entry, artifact string) (free, own bool) {
	link := filepath.Join(dir, entry)
	fi, err := root.Lstat(link)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true, false
	case err != nil, fi.Mode()&fs.ModeSymlink == 0:
		return false, false
	}
	text, err := root.Readlink(link)
	return false, err == nil && m.ownsLink(artifact, text)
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
