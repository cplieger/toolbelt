//go:build linux

package pin

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// checkCustody judges the versions directory, or its nearest existing
// ancestor before the first install, and records the verdict.
func (m *Manager) checkCustody() {
	dir := nearestExisting(m.versionsDir)
	err := m.trust.CheckCustody(dir, dir == m.versionsDir)
	if err == nil {
		m.setCustody(nil)
		return
	}
	err = fmt.Errorf("the installation root fails the custody check: %w", err)
	// Recorded before it is logged: a log handler that blocks must not keep the
	// refused tree's version in readers' hands.
	m.setCustody(err)
	m.log.Warn("this process does not exclusively control the installation tree, so a completion sentinel there is not evidence; nothing there is activated, executed or changed until the custody check passes",
		"package", m.cfg.Name, "root", m.rootRel(m.versionsDir), "reason", err.Error())
}

// requireCustody judges the versions directory itself, which install has
// just created, and refuses the install when another principal can write it.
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
func nearestExisting(dir string) string {
	for {
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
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
