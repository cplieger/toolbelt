package unpack

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"testing"
)

// TestNamedReducesADestinationFailure: a write to a file dst opened names its
// absolute path in its own text, so the entry's error keeps the label and the
// reason alone, and errors.Is still matches the errno.
func TestNamedReducesADestinationFailure(t *testing.T) {
	err := named("entry 3", &fs.PathError{Op: "write", Path: "/srv/tools/app/x/bin/tool", Err: syscall.ENOSPC})
	if err.Error() != "unpack: entry 3: write: no space left on device" || !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("named() = %v, want the label and its ENOSPC", err)
	}
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		t.Errorf("errors.As reaches the write's *fs.PathError in %v", err)
	}
}

// TestArchiveDestinationFailureNamesTheEntryAndOperation: an entry whose
// create fails names the entry's position, the operation and the reason, and
// errors.As reaches no path error under it.
func TestArchiveDestinationFailureNamesTheEntryAndOperation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/tool", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	data := tarOf(t, reg("tool", "x", 0o755))
	err = Archive(t.Context(), io.NewSectionReader(bytes.NewReader(data), 0, int64(len(data))), formatTar, root, generous, nil)
	if err == nil || err.Error() != "unpack: entry 1: openat: file exists" || !errors.Is(err, fs.ErrExist) {
		t.Errorf("Archive() = %v, want the entry's create failure with its operation", err)
	}
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		t.Errorf("errors.As reaches the create's *fs.PathError in %v", err)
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

// TestArchiveFilterStdinReadFailureNamesNoPath: a failed read of the archive
// that a filter's stdin copies names the filter and the reason, not the
// archive file's path, even when the filter exits 0.
func TestArchiveFilterStdinReadFailureNamesNoPath(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	filter := newFakeFilter(t, `cat "$1"`, tarOf(t, reg("tool", "x", 0o755)))
	src := io.NewSectionReader(failingReaderAt{&fs.PathError{Op: "read", Path: "/srv/tools/app/.download-1", Err: syscall.EIO}}, 0, 1024)
	err = Archive(t.Context(), src, formatTarXz, root, generous, filter.run)
	if err == nil || !strings.HasPrefix(err.Error(), "unpack: xz: ") || strings.Contains(err.Error(), "/srv/") || !errors.Is(err, syscall.EIO) {
		t.Errorf("Archive over an archive that fails to read = %v, want unpack: xz: and the read's EIO with no path", err)
	}
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		t.Errorf("errors.As reaches the read's *fs.PathError in %v", err)
	}
}

// failsPastReaderAt serves data and refuses every read past its end with err.
type failsPastReaderAt struct {
	data []byte
	err  error
}

func (r failsPastReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(r.data)) {
		return 0, r.err
	}
	n := copy(p, r.data[off:])
	if n < len(p) {
		return n, r.err
	}
	return n, nil
}

// TestArchiveTrailerReadFailureNamesNoPath: a failed read after the tar's
// end blocks, while the stream is drained, goes through the meter, which
// reduces it as it reduces the header reads.
func TestArchiveTrailerReadFailureNamesNoPath(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	data := tarOf(t, reg("tool", "x", 0o755))
	r := failsPastReaderAt{data: data, err: &fs.PathError{Op: "read", Path: "/srv/tools/app/.download-1", Err: syscall.EIO}}
	err = Archive(t.Context(), io.NewSectionReader(r, 0, int64(len(data))+512), formatTar, root, generous, nil)
	if err == nil || err.Error() != "unpack: reading the archive: input/output error" || !errors.Is(err, syscall.EIO) {
		t.Errorf("Archive() = %v, want the drain's EIO", err)
	}
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		t.Errorf("errors.As reaches the drain's *fs.PathError in %v", err)
	}
}
