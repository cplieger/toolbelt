package toolbelt

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/cplieger/toolbelt/v3/internal/storefault"
)

// Two servers can share one tools folder. A job locks ToolsDir and a save locks the
// lists, each for as long as it takes. A list is read anew under its lock, so
// neither server writes over what the other saved.

const (
	workLockFile = "toolbelt.lock"
	// listLockFile is another file, also where the two folders are one: a job saves
	// while it works.
	listLockFile = manifestFile + ".lock"
)

// listLockWait bounds a save's wait for another server's, which takes
// milliseconds. A package var so a test need not wait for it.
var listLockWait = 10 * time.Second

// lockWork keeps other servers out of ToolsDir until release is called.
func (e *Engine) lockWork(ctx context.Context, output func(string)) (release func(), err error) {
	return e.work.Acquire(ctx, func() {
		output("another server works in this tools folder, so this job waits for it")
	})
}

// lockToSave is lock for a read, change and write of a list, with other servers
// kept out. When ConfigDir went away (folderGone), it writes the list in use there
// first. Else the folder would hold all but tools.json after the save, as if somebody
// had deleted that file alone to begin with the seed.
func (s *store) lockToSave() (unlock func(), err error) {
	// It begins before the turn of this process's own saves, which wait as long.
	ctx, cancel := context.WithTimeout(context.Background(), listLockWait)
	defer cancel()
	// The two before mu, so that a wait for another server holds up no reader. What is
	// logged meanwhile is delivered once all are free, as in lock.
	s.saving.Lock()
	s.gate.Hold()
	free := func() {
		s.saving.Unlock()
		s.gate.Release()
	}
	gone := s.folderGone()
	// For the lock file: the write makes it too, and names what is wrong.
	_ = os.MkdirAll(filepath.Dir(s.manifestPath), managedDirMode)
	release, err := s.lists.Acquire(ctx, func() {})
	if err != nil {
		free()
		return nil, storefault.Wrap(fmt.Errorf("another server has been saving %s for %s", manifestFile, listLockWait))
	}
	s.mu.Lock()
	unlock = func() {
		s.mu.Unlock()
		release()
		free()
	}
	if gone && s.applied.kind == SeenValid && s.readFileLocked().kind == SeenAbsent {
		if err := s.commitManifestLocked(s.applied.data); err != nil {
			unlock()
			return nil, err
		}
	}
	return unlock, nil
}
