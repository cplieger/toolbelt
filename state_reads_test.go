package toolbelt

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/toolbelt/v3/internal/storefault"
)

// TestStateUnreadableRefusesEveryOperation breaks tools-state.json each way
// a read can fail and checks that readers and writers refuse with
// ErrStateUnreadable, that nothing rewrites the file, and that a second store
// on the same directory (the next boot) refuses it too, as a storefault.
func TestStateUnreadableRefusesEveryOperation(t *testing.T) {
	for name, put := range map[string]func(t *testing.T, e *Engine){
		"corrupt": func(t *testing.T, e *Engine) { writeStateFile(t, e, []byte(`{"tools":`)) },
		"wrong shape": func(t *testing.T, e *Engine) {
			writeStateFile(t, e, []byte(`{"tools":[{"bins":["a"]}]}`))
		},
		"null document":     func(t *testing.T, e *Engine) { writeStateFile(t, e, []byte(`null`)) },
		"empty object":      func(t *testing.T, e *Engine) { writeStateFile(t, e, []byte(`{}`)) },
		"null tools":        func(t *testing.T, e *Engine) { writeStateFile(t, e, []byte(`{"tools":null}`)) },
		"misspelled tools":  func(t *testing.T, e *Engine) { writeStateFile(t, e, []byte(`{"tool":{}}`)) },
		"null row":          func(t *testing.T, e *Engine) { writeStateFile(t, e, []byte(`{"tools":{"a":null}}`)) },
		"traversing bin":    func(t *testing.T, e *Engine) { writeStateFile(t, e, []byte(`{"tools":{"a":{"bins":["../x"]}}}`)) },
		"traversing pm bin": func(t *testing.T, e *Engine) { writeStateFile(t, e, []byte(`{"tools":{"a":{"pm_bins":["../x"]}}}`)) },
		"trailing data":     func(t *testing.T, e *Engine) { writeStateFile(t, e, []byte(`{"tools":{}} {}`)) },
		"oversize": func(t *testing.T, e *Engine) {
			writeStateFile(t, e, append([]byte(`{"tools":{}}`), bytes.Repeat([]byte(" "), maxStoreFileBytes)...))
		},
		"fifo": func(t *testing.T, e *Engine) {
			removeStateFile(t, e)
			if err := syscall.Mkfifo(e.store.statePath, 0o644); err != nil {
				t.Fatalf("Setup: mkfifo: %v", err)
			}
		},
		"directory": func(t *testing.T, e *Engine) {
			removeStateFile(t, e)
			if err := os.Mkdir(e.store.statePath, 0o755); err != nil {
				t.Fatalf("Setup: %v", err)
			}
		},
		"stat error": func(t *testing.T, e *Engine) {
			e.store.open = func(path string) (*os.File, error) {
				f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
				if err == nil && path == e.store.statePath {
					_ = f.Close()
				}
				return f, err
			}
		},
		"read error": func(t *testing.T, e *Engine) {
			e.store.open = func(path string) (*os.File, error) {
				if path == e.store.statePath {
					return os.OpenFile(path, os.O_WRONLY, 0)
				}
				return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			}
		},
		"open error": func(t *testing.T, e *Engine) {
			e.store.open = func(path string) (*os.File, error) {
				if path == e.store.statePath {
					return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
				}
				return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEngine(t, nil)
			addManual(t, e, "a", nil)
			put(t, e)
			before, beforeData := stateFileSnapshot(e)

			if _, err := e.Inventory(); !errors.Is(err, ErrStateUnreadable) {
				t.Errorf("Inventory() = %v, want ErrStateUnreadable", err)
			}
			if _, _, err := e.Reconcile(ReconcileMissing); !errors.Is(err, ErrStateUnreadable) {
				t.Errorf("Reconcile() = %v, want ErrStateUnreadable", err)
			}
			if err := e.store.setToolStatus("a", func(s *ToolStatus) { s.LastError = "x" }); !errors.Is(err, ErrStateUnreadable) {
				t.Errorf("setToolStatus() = %v, want ErrStateUnreadable", err)
			}
			if after, afterData := stateFileSnapshot(e); before != after || !bytes.Equal(beforeData, afterData) {
				t.Errorf("state file changed from %v %q to %v %q", before, beforeData, after, afterData)
			}
			next := newStore(filepath.Dir(e.store.statePath), nil, slog.Default())
			next.open = e.store.open
			_, err := next.State()
			if !errors.Is(err, ErrStateUnreadable) {
				t.Errorf("second boot State() = %v, want ErrStateUnreadable", err)
			}
			// A storefault is answered 500 with fixed text, and the text names
			// the file by base name only, since it also reaches job records.
			if !storefault.Is(err) || strings.Contains(err.Error(), filepath.Dir(e.store.statePath)) {
				t.Errorf("State() = %v, want a storefault naming no host path", err)
			}
			if _, ok := errors.AsType[*fs.PathError](err); ok {
				t.Errorf("errors.As reaches an *fs.PathError in State() = %v", err)
			}
		})
	}
}

// TestStateEmptyToolsIsEmpty: an empty tools object, the file a fresh
// engine writes, is an empty state, and a row omitting optional members reads.
func TestStateEmptyToolsIsEmpty(t *testing.T) {
	for doc, want := range map[string]int{`{"tools":{}}`: 0, `{"tools":{"a":{"installed_version":"1"}}}`: 1} {
		e := newTestEngine(t, nil)
		writeStateFile(t, e, []byte(doc))
		if st, err := e.store.State(); err != nil || len(st.Tools) != want {
			t.Errorf("State() of %s = %+v, %v, want %d rows", doc, st, err, want)
		}
	}
}

// TestStateAbsentIsEmpty keeps genuine absence the one empty state.
func TestStateAbsentIsEmpty(t *testing.T) {
	st, err := newStore(t.TempDir(), nil, slog.Default()).State()
	if err != nil || len(st.Tools) != 0 {
		t.Errorf("State() = %+v, %v, want an empty state", st, err)
	}
}

// stateFileSnapshot is the state file's type and, for a regular file, its
// bytes; reading a FIFO would block.
func stateFileSnapshot(e *Engine) (os.FileMode, []byte) {
	info, err := os.Lstat(e.store.statePath)
	if err != nil {
		return 0, nil
	}
	if !info.Mode().IsRegular() {
		return info.Mode().Type(), nil
	}
	data, _ := os.ReadFile(e.store.statePath)
	return info.Mode().Type(), data
}

func writeStateFile(t *testing.T, e *Engine, data []byte) {
	t.Helper()
	if err := os.WriteFile(e.store.statePath, data, 0o644); err != nil {
		t.Fatalf("Setup: %v", err)
	}
}

func removeStateFile(t *testing.T, e *Engine) {
	t.Helper()
	if err := os.Remove(e.store.statePath); err != nil {
		t.Fatalf("Setup: %v", err)
	}
}
