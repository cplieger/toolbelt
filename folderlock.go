package toolbelt

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// lockFile is what a running engine locks in ConfigDir and in ToolsDir. It is no
// lock on the folder itself, since an app may hold one there already.
const lockFile = "toolbelt.lock"

// folderLocks are the locks an engine holds until Shutdown is done. The kernel
// frees them when the process ends in any other way.
type folderLocks []*filesafe.Lease

func (l folderLocks) release() {
	for _, held := range l {
		_ = held.Close() // nothing was written through it
	}
}

// InUseError is New's refusal of a folder that a running engine uses. It matches
// ErrInUse.
type InUseError struct {
	// Folder is the field of Config that names it, "ConfigDir" or "ToolsDir".
	Folder string
}

func (e *InUseError) Error() string { return ErrInUse.Error() + ": " + e.Folder }

// Is makes errors.Is(err, ErrInUse) match.
func (*InUseError) Is(target error) bool { return target == ErrInUse }

// lockFolders keeps a second engine out of an app's two folders, where both would
// write one list and install into one tree. A folder that cannot be locked, as on
// a share without locks, is used all the same, with a warning.
func lockFolders(log *slog.Logger, folders [2]folder) (folderLocks, error) {
	var held folderLocks
	var first os.FileInfo
	for _, f := range folders {
		lease, fi, err := lockFolder(f.dir, first)
		switch {
		case errors.Is(err, filesafe.ErrLeaseHeld):
			held.release()
			return nil, &InUseError{Folder: f.name}
		case err != nil:
			log.Warn("toolbelt: this folder cannot be locked, so a second server that uses it would not be refused",
				"dir", f.name, "error", oserr.Reduce(err))
		case lease != nil:
			held = append(held, lease)
		}
		first = fi
	}
	return held, nil
}

// lockFolder makes dir and locks it, unless it is locked, the folder that has just
// been: in one process too, a second lock on one file is refused.
func lockFolder(dir string, locked os.FileInfo) (*filesafe.Lease, os.FileInfo, error) {
	if err := os.MkdirAll(dir, managedDirMode); err != nil {
		return nil, nil, err
	}
	fi, err := os.Stat(dir)
	if err != nil || locked != nil && os.SameFile(locked, fi) {
		return nil, fi, err
	}
	lease, err := filesafe.TryLease(filepath.Join(dir, lockFile))
	return lease, fi, err
}
