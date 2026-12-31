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

// ManifestProblem says why tools.json cannot be used, nil when it can. A file
// that is gone is one too while the engine waits for the repair of the one that
// was there. It reads the file and changes nothing.
func (e *Engine) ManifestProblem() error { return e.store.problem() }

func (s *store) problem() error {
	defer s.lock()()
	r := s.readManifestLocked()
	if r.kind == SeenAbsent {
		r = s.applied
	}
	if r.kind == SeenUnreadable {
		return baseError(r.err)
	}
	return nil
}

// tellChangeLocked logs once that a tools.json which was good has a mistake now, and
// once that it is repaired. watchBrokenList tells it of one that was broken at the
// start.
func (s *store) tellChangeLocked(r *manifestRead) {
	broken := r.kind == SeenUnreadable
	if s.applied.kind != SeenValid || r.kind == SeenAbsent || broken == s.broken {
		return
	}
	s.broken = broken
	if broken {
		s.log.Error("tools.list.edit_unusable", "detail", "tools.json can no longer be used, and the last version of it that was good counts until it is repaired.", "path", manifestFile, "reason", r.err)
		return
	}
	s.log.Info("tools.list.usable", "detail", "tools.json can be used again.", "path", manifestFile)
}

// watchBrokenList waits for a tools.json the engine can use in place of the one
// refused for cause, nil for none, and then converges to it. It ends there:
// later edits are read by the calls that need them.
func (e *Engine) watchBrokenList(cause error) {
	if cause == nil {
		return
	}
	e.log.Error("tools.list.unusable", "detail", "tools.json cannot be used, and nothing is installed, changed or removed until it is repaired.", "path", manifestFile, "reason", cause)
	e.active.Go(func() {
		tick := time.NewTicker(brokenListPoll)
		defer tick.Stop()
		for {
			select {
			case <-e.life.Done():
				return
			case <-tick.C:
			}
			if e.store.recheck() {
				e.log.Info("tools.list.usable", "detail", "tools.json can be used again.", "path", manifestFile)
				e.queueReconcile()
				return
			}
		}
	})
}

// recheck adopts a tools.json that can be used again. An absent one is waited
// for like a broken one, since a person can have moved it away to repair it, and
// the seed in its place would remove every tool it lacks.
func (s *store) recheck() (usable bool) {
	defer s.lock()()
	if s.applied.kind == SeenValid {
		// A write of the engine or SyncManifest was first.
		return true
	}
	r := s.readManifestLocked()
	if r.kind == SeenAbsent {
		return false
	}
	s.applied = r
	if r.kind == SeenValid {
		s.foreign = false
		return true
	}
	return false
}

// awaitsRepair reports whether err, of initFiles, is a tools.json that a person
// has to repair, and not one the disk withholds or a seed the app got wrong.
func (s *store) awaitsRepair(err error) bool {
	return s.applied.kind == SeenUnreadable && errors.Is(err, ErrManifestInvalid)
}
