package pin

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// publishConvenienceLinks republishes <Root>/<LinkDir>/<Name> into sel's directory
// and retracts every other link this manager owns there and every link it owns in
// FormerLinkDirs, so no link dangles once the old version is pruned.
// Non-authoritative: every failure only warns.
// Link directories are commonly co-owned, so only an empty slot or this manager's
// own link is replaced or removed ([Manager.ownsLink]).
func (m *Manager) publishConvenienceLinks(sel selection) {
	if m.cfg.LinkDir == "" && len(m.cfg.FormerLinkDirs) == 0 {
		return
	}
	root, err := os.OpenRoot(m.cfg.Root)
	if err != nil {
		m.log.Warn("pin.link.folder_unusable", "detail", "The folder of the app's own program could not be opened, so its link is not renewed, which the app itself does not need.",
			"package", m.cfg.Name, "reason", oserr.Reduce(err).Error())
		return
	}
	defer root.Close()
	var linkDirInfo fs.FileInfo
	if m.cfg.LinkDir != "" {
		linkDirInfo = m.publishInLinkDir(root, sel)
		if _, err := root.Stat(m.cfg.LinkDir); linkDirInfo == nil && !errors.Is(err, fs.ErrNotExist) {
			if len(m.cfg.FormerLinkDirs) > 0 {
				m.log.Warn("pin.old_link.cleanup_skipped", "detail", "No old link is removed, because the folder for links could not be read and an old folder may be the same one.",
					"package", m.cfg.Name, "path", m.cfg.LinkDir)
			}
			return
		}
	}
	for _, dir := range m.cfg.FormerLinkDirs {
		m.retractFormerLinks(root, dir, linkDirInfo)
	}
}

// publishInLinkDir points the primary's link in LinkDir at sel and retracts the
// strays beside it. It returns the link dir's FileInfo, nil when the link dir
// could not be made, opened or examined. Every link change goes through one
// handle; only the directory sync after one resolves the name again.
func (m *Manager) publishInLinkDir(root *os.Root, sel selection) fs.FileInfo {
	err := root.MkdirAll(m.cfg.LinkDir, dirMode)
	var dir *os.Root
	if err == nil {
		dir, err = root.OpenRoot(m.cfg.LinkDir)
	}
	if err != nil {
		m.log.Warn("pin.link.folder_unusable", "detail", "The folder for links could not be made or opened, so the command is not linked, which the app itself does not need.",
			"package", m.cfg.Name, "path", m.cfg.LinkDir, "reason", oserr.Reduce(err).Error())
		return nil
	}
	defer dir.Close()
	info, err := dir.Stat(".")
	if err != nil {
		m.log.Warn("pin.link.folder_unusable", "detail", "The folder for links could not be read, so the command is not linked, which the app itself does not need.",
			"package", m.cfg.Name, "path", m.cfg.LinkDir, "reason", oserr.Reduce(err).Error())
		return nil
	}
	// Selection proved the primary is a self-contained executable.
	changed := m.publishLink(dir, m.primary, filepath.Join(sel.dir, m.primary))
	changed = m.retractOwnLinks(dir, m.cfg.LinkDir, true) || changed
	if !changed {
		return info
	}
	if err := m.syncDir(filepath.Join(m.cfg.Root, m.cfg.LinkDir)); err != nil {
		m.log.Warn("pin.link.not_durable", "detail", "The command is linked, but the disk did not confirm it.",
			"package", m.cfg.Name, "path", m.cfg.LinkDir, "reason", oserr.Reduce(err).Error())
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
		dir, err = root.OpenRoot(name)
	}
	if err != nil {
		m.log.Warn("pin.old_link.kept", "detail", "The links in a folder used before are left alone, because it could not be opened.",
			"package", m.cfg.Name, "path", name, "reason", oserr.Reduce(err).Error())
		return
	}
	defer dir.Close()
	info, err := dir.Stat(".")
	switch {
	case err != nil:
		m.log.Warn("pin.old_link.kept", "detail", "The links in a folder used before are left alone, because it could not be read.",
			"package", m.cfg.Name, "path", name, "reason", oserr.Reduce(err).Error())
		return
	case linkDir != nil && os.SameFile(info, linkDir):
		m.log.Debug("pin.old_link.same_folder", "detail", "A folder for links used before is today's folder, so nothing is removed there.",
			"package", m.cfg.Name, "path", name)
		return
	}
	if !m.retractOwnLinks(dir, name, false) {
		return
	}
	if err := m.syncDir(filepath.Join(m.cfg.Root, name)); err != nil {
		m.log.Warn("pin.old_link.not_durable", "detail", "Old links are removed, but the disk did not confirm it.",
			"package", m.cfg.Name, "path", name, "reason", oserr.Reduce(err).Error())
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
		m.log.Warn("pin.link.failed", "detail", "The link of the command was not renewed, so it may be missing or lead to the version before.",
			"package", m.cfg.Name, "path", filepath.Join(m.cfg.LinkDir, staged), "reason", oserr.Reduce(err).Error())
		return false
	}
	if err := m.rename(dir, staged, name); err != nil {
		_ = dir.Remove(staged)
		m.log.Warn("pin.link.failed", "detail", "The link of the command was not renewed, so it may be missing or lead to the version before.",
			"package", m.cfg.Name, "path", link, "reason", oserr.Reduce(err).Error())
		return false
	}
	m.log.Debug("pin.link.created", "detail", "The command is linked.",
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
		m.log.Warn("pin.link.failed", "detail", "The link of the command was not renewed, because what stands at its name could not be read.",
			"package", m.cfg.Name, "path", path, "reason", oserr.Reduce(err).Error())
		return false
	case !free && !own && (entry != artifact || !m.leftByMove(dir, entry)):
		m.log.Warn("pin.link.name_taken", "detail", "The command is not linked, because something else has its name.",
			"package", m.cfg.Name, "path", path)
		return false
	case own && removeOwn:
		if err := dir.Remove(entry); err != nil {
			m.log.Warn("pin.link.failed", "detail", "The link of the command was not renewed, because a left-over link could not be deleted.",
				"package", m.cfg.Name, "path", path, "reason", oserr.Reduce(err).Error())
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
		m.log.Warn("pin.old_link.kept", "detail", "The old links in a folder are left alone, because it could not be read.",
			"package", m.cfg.Name, "path", name, "reason", oserr.Reduce(err).Error())
		return false
	}
	changed := false
	for _, e := range entries {
		if e.Type()&fs.ModeSymlink == 0 {
			continue
		}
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
		m.log.Warn("pin.old_link.kept", "detail", "An old link is left alone, because it could not be read, and may lead nowhere.",
			"package", m.cfg.Name, "path", link, "reason", oserr.Reduce(err).Error())
		return false
	}
	if !own {
		return false
	}
	if err := dir.Remove(entry); err != nil {
		m.log.Warn("pin.old_link.not_removed", "detail", "An old link could not be deleted and may lead nowhere.",
			"package", m.cfg.Name, "path", link, "reason", oserr.Reduce(err).Error())
		return false
	}
	m.log.Debug("pin.old_link.removed", "detail", "An old link is removed.",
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

// leftByMove reports whether the entry of dir is this manager's link from before
// Root was moved: the same version is here, and the link leads nowhere, or to the
// very file here by Root's old name.
func (m *Manager) leftByMove(dir *os.Root, name string) bool {
	text, err := dir.Readlink(name)
	if err != nil || !filepath.IsAbs(text) || filepath.Clean(text) != text || filepath.Base(text) != name {
		return false
	}
	version := filepath.Dir(text)
	if filepath.Base(filepath.Dir(version)) != filepath.Base(m.versionsDir) {
		return false
	}
	here, err := os.Stat(filepath.Join(m.versionsDir, filepath.Base(version), name))
	if err != nil {
		return false
	}
	there, err := os.Stat(text)
	return errors.Is(err, fs.ErrNotExist) || err == nil && os.SameFile(there, here)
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
