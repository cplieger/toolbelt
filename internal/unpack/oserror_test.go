package unpack

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"syscall"
	"testing"
)

// TestNamedReducesADestinationFailure: a write to a file dst opened names its
// absolute path in its own text, so the entry's error keeps the entry's name
// and the reason alone, and errors.Is still matches the errno.
func TestNamedReducesADestinationFailure(t *testing.T) {
	err := named("bin/tool", &fs.PathError{Op: "write", Path: "/srv/tools/app/x/bin/tool", Err: syscall.ENOSPC})
	if err.Error() != "unpack: bin/tool: no space left on device" || !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("named() = %v, want the entry and its ENOSPC", err)
	}
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		t.Errorf("errors.As reaches the write's *fs.PathError in %v", err)
	}
}

// failingReaderAt refuses every read with err.
type failingReaderAt struct{ err error }

func (r failingReaderAt) ReadAt([]byte, int64) (int, error) { return 0, r.err }

// TestArchiveReadFailureNamesNoPath: a failed read of the archive's file is
// reported as a failed read of the archive and its reason, not the file's
// path.
func TestArchiveReadFailureNamesNoPath(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	src := io.NewSectionReader(failingReaderAt{&fs.PathError{Op: "read", Path: "/srv/tools/app/.download-1", Err: syscall.EIO}}, 0, 1024)
	err = Archive(t.Context(), src, formatTar, root, generous, nil)
	if err == nil || err.Error() != "unpack: reading the archive: input/output error" || !errors.Is(err, syscall.EIO) {
		t.Errorf("Archive() = %v, want the archive read's EIO", err)
	}
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		t.Errorf("errors.As reaches the read's *fs.PathError in %v", err)
	}
}
