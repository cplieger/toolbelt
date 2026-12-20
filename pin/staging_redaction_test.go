//go:build linux

package pin

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestEnsureStagingFailureNamesNoServerPath: a staging step's
// operating-system failure reaches Ensure's error and LastError as the step
// and its reason, never the server path the failure's own text names, and
// errors.Is still matches the errno. LastError can reach an app's clients.
func TestEnsureStagingFailureNamesNoServerPath(t *testing.T) {
	syncFails := func(match func(env *fakeEnv, path string) bool) func(*fakeEnv) {
		return func(env *fakeEnv) {
			env.onSync = func(path string) error {
				if match(env, path) {
					return &fs.PathError{Op: "sync", Path: path, Err: syscall.EIO}
				}
				return nil
			}
		}
	}
	renameFails := func(base string) func(*fakeEnv) {
		return func(env *fakeEnv) {
			env.onRename = func(oldpath, newpath string) error {
				if filepath.Base(newpath) == base {
					return &os.LinkError{Op: "renameat", Old: oldpath, New: newpath, Err: syscall.EIO}
				}
				return nil
			}
		}
	}
	startFails := func(bin string) error { return &fs.PathError{Op: "fork/exec", Path: bin, Err: syscall.EIO} }
	tests := map[string]func(*fakeEnv){
		"syncing the artifact": syncFails(func(_ *fakeEnv, path string) bool {
			return filepath.Base(path) == toolName && strings.Contains(path, stagePrefix)
		}),
		"syncing the completion sentinel": syncFails(func(_ *fakeEnv, path string) bool {
			return filepath.Base(path) == sentinelName
		}),
		"syncing the staged version directory": syncFails(func(_ *fakeEnv, path string) bool {
			return filepath.Base(path) == stageVersionDir && strings.Contains(path, stagePrefix)
		}),
		"syncing the installation root": syncFails(func(env *fakeEnv, path string) bool {
			return path == env.versionsRoot()
		}),
		"moving the artifact":              renameFails(toolName),
		"publishing the version directory": renameFails(pinnedVersion),
		"probing the staged artifact": func(env *fakeEnv) {
			env.onProbe = func(bin string) ([]byte, error) { return nil, startFails(bin) }
		},
		"a required assertion at the staged gate": func(env *fakeEnv) {
			env.onAssert = func(bin string, _ []string) error { return startFails(bin) }
		},
	}
	for name, inject := range tests {
		t.Run(name, func(t *testing.T) {
			env := newFakeEnv(t)
			inject(env)
			m := env.manager()

			err := m.Ensure(t.Context())
			if !errors.Is(err, syscall.EIO) {
				t.Fatalf("Ensure() = %v, want the injected EIO", err)
			}
			for what, text := range map[string]string{"Ensure's error": err.Error(), "LastError": m.state.LastError} {
				if text == "" || strings.Contains(text, env.root) {
					t.Errorf("%s = %q, want the failure named with no path under %s", what, text, env.root)
				}
			}
			if _, ok := errors.AsType[*fs.PathError](err); ok {
				t.Errorf("errors.As reaches an *fs.PathError in %v", err)
			}
			if _, ok := errors.AsType[*os.LinkError](err); ok {
				t.Errorf("errors.As reaches an *os.LinkError in %v", err)
			}
		})
	}
}

// TestEnsureStagedRefusalNamesNoServerPath: a staged artifact the gate
// refuses is named by its path under Root.
func TestEnsureStagedRefusalNamesNoServerPath(t *testing.T) {
	tests := map[string]func(*fakeEnv){
		"no executable":     func(env *fakeEnv) { env.archiveLacksArtifacts = true },
		"no version answer": func(env *fakeEnv) { env.onProbe = func(string) ([]byte, error) { return []byte("\n"), nil } },
	}
	for name, inject := range tests {
		t.Run(name, func(t *testing.T) {
			env := newFakeEnv(t)
			inject(env)
			m := env.manager()

			err := m.Ensure(t.Context())
			if err == nil {
				t.Fatal("Ensure() = nil, want the staged gate's refusal")
			}
			for what, text := range map[string]string{"Ensure's error": err.Error(), "LastError": m.state.LastError} {
				if !strings.Contains(text, stagePrefix) || strings.Contains(text, env.root) {
					t.Errorf("%s = %q, want the staged artifact named under Root, with no path under %s", what, text, env.root)
				}
			}
		})
	}
}

// failingWriter refuses every write with err.
type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

// TestCopyWithStallGuardNamesAFailedDestination: a write the archive file
// refuses, as on a full volume, reads as the archive file's failure and its
// reason, not as a failed read of the body, and names no path.
func TestCopyWithStallGuardNamesAFailedDestination(t *testing.T) {
	full := failingWriter{&fs.PathError{Op: "write", Path: "/srv/tools/app-versions/.download-1", Err: syscall.ENOSPC}}
	err := copyWithStallGuard(func() {}, full, strings.NewReader("archive"), time.Minute)
	if err == nil || err.Error() != "writing the archive file: no space left on device" || !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("copyWithStallGuard() = %v, want the archive file's ENOSPC", err)
	}
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		t.Errorf("errors.As reaches the write's *fs.PathError in %v", err)
	}
}
