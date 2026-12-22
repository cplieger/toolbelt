package pin

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// checkCustody judges the versions directory itself and records the verdict,
// so no scan, sweep, probe or write under Root acts on a tree whose own
// directory was not judged. On a first start [Manager.makeDir] creates it, and a
// failure to create it is the verdict.
func (m *Manager) checkCustody() {
	err := m.makeDir(m.versionsDir, os.OpenRoot)
	if err == nil {
		err = m.trust.CheckCustody(m.versionsDir, true)
	}
	switch {
	case errors.Is(err, filesafe.ErrNoCustody):
		m.refuseCustody(err)
	case err != nil:
		m.setCustody(oserr.Failure("creating the installation root", err))
	default:
		m.setCustody(nil)
	}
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

// makeDir creates dir when it does not exist, once its nearest existing
// ancestor passes the custody check, whose refusal it returns, and open opens
// that ancestor. Every missing directory is created one at a time from there and
// entered only once this call made it, so a name another principal plants on
// the way fails with fs.ErrExist, never followed; dir itself is only made, since
// the caller judges it next. It requests dirMode and does not read the result
// back: what the filesystem stored is the custody check's question.
func (m *Manager) makeDir(dir string, open func(ancestor string) (*os.Root, error)) error {
	ancestor := m.nearestExisting(dir)
	if ancestor == dir {
		return nil
	}
	if err := m.trust.CheckCustody(ancestor, false); err != nil {
		return err
	}
	parent, err := open(ancestor)
	if err != nil {
		return err
	}
	rel, _ := filepath.Rel(ancestor, dir)
	names := strings.Split(rel, string(filepath.Separator))
	last := len(names) - 1
	for _, name := range names[:last] {
		next, err := enterNewDir(parent, name)
		_ = parent.Close()
		if err != nil {
			return err
		}
		parent = next
	}
	defer parent.Close()
	return parent.Mkdir(names[last], dirMode)
}

// enterNewDir creates name in dir and opens it. An entry already there fails
// with fs.ErrExist.
func enterNewDir(dir *os.Root, name string) (*os.Root, error) {
	if err := dir.Mkdir(name, dirMode); err != nil {
		return nil, err
	}
	return dir.OpenRoot(name)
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
