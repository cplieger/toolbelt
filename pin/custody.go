//go:build linux

package pin

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// checkCustody judges the versions directory itself and records the verdict,
// so no scan, sweep, probe or write under Root acts on a tree whose own
// directory was not judged. On a first start, when the directory does not exist
// yet, its nearest existing ancestor is judged first: a refusal there ends the
// check with nothing created. Under a clean one the directory is created, then
// judged, and a failure to create it is the verdict.
func (m *Manager) checkCustody() {
	if dir := m.nearestExisting(m.versionsDir); dir != m.versionsDir {
		if err := m.trust.CheckCustody(dir, false); err != nil {
			m.refuseCustody(err)
			return
		}
		if err := m.createVersionsDir(dir); err != nil {
			m.setCustody(err)
			return
		}
	}
	if err := m.trust.CheckCustody(m.versionsDir, true); err != nil {
		m.refuseCustody(err)
		return
	}
	m.setCustody(nil)
}

// refuseCustody records a custody refusal of the installation tree and warns.
func (m *Manager) refuseCustody(err error) {
	err = fmt.Errorf("the installation root fails the custody check: %w", err)
	// Recorded before it is logged: a log handler that blocks must not keep the
	// refused tree's version in readers' hands.
	m.setCustody(err)
	m.log.Warn("this process does not exclusively control the installation tree, so a completion sentinel there is not evidence; nothing there is activated, executed or changed until the custody check passes",
		"package", m.cfg.Name, "root", m.rootRel(m.versionsDir), "reason", err.Error())
}

// createVersionsDir creates the versions directory, and every missing directory
// above it, through an [os.Root] on ancestor, the nearest existing directory,
// which custody judged: a name another principal plants on the way cannot carry
// the creation outside it. It requests dirMode and does not read the result
// back: what the filesystem stored is the custody check's question.
func (m *Manager) createVersionsDir(ancestor string) error {
	root, err := os.OpenRoot(ancestor)
	if err != nil {
		return osFailure("creating the installation root", err)
	}
	defer root.Close()
	rel, _ := filepath.Rel(ancestor, m.versionsDir)
	if err := root.MkdirAll(rel, dirMode); err != nil {
		return osFailure("creating the installation root", err)
	}
	return nil
}

// requireCustody judges the versions directory again during an install, before
// it fetches and before it stages, and refuses the install when another
// principal can write it.
func (m *Manager) requireCustody() error {
	err := m.trust.CheckCustody(m.versionsDir, true)
	if err != nil {
		err = fmt.Errorf("the installation root fails the custody check: %w", err)
	}
	m.setCustody(err)
	return err
}

// nearestExisting returns dir or its closest ancestor that exists. It stops at
// a path it cannot examine for any reason but its absence, so the check judges
// and refuses that path rather than vouching for an ancestor.
func (m *Manager) nearestExisting(dir string) string {
	for {
		if _, err := m.lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return dir
		}
		dir = parent
	}
}

// setCustody records the verdict under the state lock. A refusal withdraws the
// active version and marks the phase failed in the same acquisition, so no
// reader is handed an artifact from a tree this operation has just refused, or
// told it is still installing; the operation then ends at
// [Manager.recordUnavailable].
func (m *Manager) setCustody(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.custodyErr = err
	if err != nil {
		m.active = selection{}
		m.assertionsOK = false
		m.phase = phaseFailed
	}
}

// custodyVerdict returns the last recorded verdict.
func (m *Manager) custodyVerdict() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.custodyErr
}
