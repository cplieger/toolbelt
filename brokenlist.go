package toolbelt

import (
	"errors"
	"time"
)

// An engine that starts over a tools.json it refuses changes nothing: each call
// and job answers ErrManifestInvalid, so what is installed keeps working. It
// watches the file and goes on by itself once a person has repaired it.

// brokenListPoll is how often a refused tools.json is read again. A package var
// so a test need not wait for it.
var brokenListPoll = 10 * time.Second

// ManifestProblem says why tools.json on disk cannot be used, nil when it can
// or is absent. It reads the file and changes nothing.
func (e *Engine) ManifestProblem() error { return e.store.problem() }

func (s *store) problem() error {
	defer s.lock()()
	if r := s.readManifestLocked(); r.kind == SeenUnreadable {
		return baseError(r.err)
	}
	return nil
}

// watchBrokenList waits for a tools.json the engine can use in place of the one
// refused for cause, nil for none, and then converges to it. It ends there:
// later edits are read by the calls that need them.
func (e *Engine) watchBrokenList(cause error) {
	if cause == nil {
		return
	}
	e.log.Error("toolbelt: tools.json cannot be used, so nothing is installed, changed or removed until it is repaired", "path", manifestFile, "error", cause)
	e.active.Go(func() {
		tick := time.NewTicker(brokenListPoll)
		defer tick.Stop()
		gone := false
		for {
			select {
			case <-e.life.Done():
				return
			case <-tick.C:
			}
			usable, absent, err := e.store.recheck(gone)
			if err != nil {
				e.log.Error("toolbelt: the seed tools.json was not written", "error", err)
			}
			if usable {
				e.log.Info("toolbelt: tools.json can be used again", "path", manifestFile)
				e.queueReconcile()
				return
			}
			gone = absent
		}
	})
}

// recheck adopts a tools.json that can be used again. An absent one becomes the
// seed when the read before found none either (gone), since an editor can save
// by moving the old file away first.
func (s *store) recheck(gone bool) (usable, absent bool, err error) {
	defer s.lock()()
	r := s.readManifestLocked()
	switch {
	case s.applied.kind == SeenValid:
		// A write of the engine or SyncManifest was first.
		return true, false, nil
	case r.kind == SeenValid:
		s.applied, s.foreign = r, false
		return true, false, nil
	case r.kind == SeenAbsent && gone:
		if err := s.writeSeedLocked(); err != nil {
			return false, true, err
		}
		s.foreign = false
		return true, false, nil
	case r.kind == SeenUnreadable:
		s.applied = r
	}
	return false, r.kind == SeenAbsent, nil
}

// awaitsRepair reports whether err, of initFiles, is a tools.json that a person
// has to repair, and not one the disk withholds or a seed the app got wrong.
func (s *store) awaitsRepair(err error) bool {
	return s.applied.kind == SeenUnreadable && errors.Is(err, ErrManifestInvalid)
}
