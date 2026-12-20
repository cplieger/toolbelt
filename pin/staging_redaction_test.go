//go:build linux

package pin

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// recordedLastError reads last_error from the state file pin wrote.
func recordedLastError(t *testing.T, env *fakeEnv) string {
	t.Helper()
	data, err := os.ReadFile(env.statePath())
	if err != nil {
		t.Fatalf("reading the state record: %v", err)
	}
	var rec struct {
		LastError string `json:"last_error"`
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("decoding the state record %q: %v", data, err)
	}
	return rec.LastError
}

// TestEnsureStagingFailureNamesNoServerPath: a staging step's
// operating-system failure reaches Ensure's error, LastError and the install
// warning's reason as the step and its reason, never the server path the
// failure's own text names, and errors.Is still matches the errno. LastError
// can reach an app's clients.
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
	startFails := func(bin string) error {
		return &startError{err: &fs.PathError{Op: "fork/exec", Path: bin, Err: syscall.EIO}}
	}
	// want is the step the error names; every case also names EIO's reason.
	tests := map[string]struct {
		inject func(*fakeEnv)
		want   string
	}{
		"syncing the artifact": {syncFails(func(_ *fakeEnv, path string) bool {
			return filepath.Base(path) == toolName && strings.Contains(path, stagePrefix)
		}), "syncing " + toolName},
		"syncing the completion sentinel": {syncFails(func(_ *fakeEnv, path string) bool {
			return filepath.Base(path) == sentinelName
		}), "syncing the completion sentinel"},
		"syncing the staged version directory": {syncFails(func(_ *fakeEnv, path string) bool {
			return filepath.Base(path) == stageVersionDir && strings.Contains(path, stagePrefix)
		}), "syncing the staged version directory"},
		"syncing the installation root": {syncFails(func(env *fakeEnv, path string) bool {
			return path == env.versionsRoot()
		}), "syncing the installation root"},
		"moving the artifact":              {renameFails(toolName), "moving it into the staged version directory"},
		"publishing the version directory": {renameFails(pinnedVersion), "publishing the version directory"},
		"probing the staged artifact": {func(env *fakeEnv) {
			env.onProbe = func(bin string) ([]byte, error) { return nil, startFails(bin) }
		}, "probing the staged artifact"},
		"a required assertion at the staged gate": {func(env *fakeEnv) {
			env.onAssert = func(bin string, _ []string) error { return startFails(bin) }
		}, "refusing to publish a version whose required assertion"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			env := newFakeEnv(t)
			tc.inject(env)
			m := env.manager()

			err := m.Ensure(t.Context())
			if !errors.Is(err, syscall.EIO) {
				t.Fatalf("Ensure() = %v, want the injected EIO", err)
			}
			warned := logs.at(slog.LevelWarn, "pinned")
			if len(warned) != 1 || warned[0].attrs["reason"] != err.Error() {
				t.Errorf("install warnings = %v, want one whose reason is Ensure's error %q", warned, err)
			}
			for what, text := range map[string]string{"Ensure's error": err.Error(), "the recorded LastError": recordedLastError(t, env)} {
				if !strings.Contains(text, tc.want) || !strings.Contains(text, syscall.EIO.Error()) || strings.Contains(text, env.root) {
					t.Errorf("%s = %q, want %q and %q with no path under %s", what, text, tc.want, syscall.EIO.Error(), env.root)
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

// TestEnsureStagedRefusalNamesNoServerPath: a staged artifact the move or the
// gate refuses is named by its path under Root, in the unpacked archive or in
// the staged version directory, and an answer that is not a version, such as a
// warning ending in a path, is no version.
func TestEnsureStagedRefusalNamesNoServerPath(t *testing.T) {
	answer := func(text func(env *fakeEnv) string) func(*fakeEnv) {
		return func(env *fakeEnv) {
			env.onProbe = func(string) ([]byte, error) { return []byte(text(env)), nil }
		}
	}
	unpacked := filepath.Join(stageExtractDir, toolArtifactDir, toolName)
	moved := filepath.Join(stageVersionDir, toolName)
	tests := map[string]struct {
		inject func(*fakeEnv)
		want   string
		staged string
	}{
		"no executable":     {func(env *fakeEnv) { env.archiveLacksArtifacts = true }, "no self-contained executable at ", unpacked},
		"no version answer": {answer(func(*fakeEnv) string { return "\n" }), "produced no parseable version at ", moved},
		"a path as the answer": {answer(func(env *fakeEnv) string {
			return "warning: no settings at " + filepath.Join(env.root, "settings.json") + "\n"
		}), "produced no parseable version at ", moved},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			env := newFakeEnv(t)
			tc.inject(env)
			m := env.manager()

			err := m.Ensure(t.Context())
			if err == nil {
				t.Fatal("Ensure() = nil, want the staged gate's refusal")
			}
			// The staged binary's path under Root: <Name>-versions/.stage-*/ and its
			// place in the staging tree.
			staged := regexp.MustCompile(regexp.QuoteMeta(tc.want+filepath.Join(filepath.Base(env.versionsRoot()), stagePrefix)) +
				`[^/]+/` + regexp.QuoteMeta(tc.staged))
			for what, text := range map[string]string{"Ensure's error": err.Error(), "the recorded LastError": recordedLastError(t, env)} {
				if !staged.MatchString(text) || strings.Contains(text, env.root) {
					t.Errorf("%s = %q, want it to match %s, with no path under %s", what, text, staged, env.root)
				}
			}
		})
	}
}

// TestRescanAssertionFailureNamesNoServerPath: an installed binary's required
// assertion that cannot start is recorded and logged with its reason, not its
// path.
func TestRescanAssertionFailureNamesNoServerPath(t *testing.T) {
	logs := captureLogs(t)
	env := newFakeEnv(t)
	m := env.manager()
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Setup: Ensure() = %v", err)
	}
	env.onAssert = func(bin string, _ []string) error {
		return &startError{err: &fs.PathError{Op: "fork/exec", Path: bin, Err: syscall.EIO}}
	}

	_, err := m.Rescan(t.Context())
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("Rescan() = %v, want the assertion's EIO", err)
	}
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		t.Errorf("errors.As reaches an *fs.PathError in %v", err)
	}
	for what, text := range map[string]string{"Rescan's error": err.Error(), "the recorded LastError": recordedLastError(t, env)} {
		if !strings.Contains(text, "required assertion") || !strings.Contains(text, syscall.EIO.Error()) || strings.Contains(text, env.root) {
			t.Errorf("%s = %q, want the required assertion and its EIO with no path under %s", what, text, env.root)
		}
	}
	if got := logs.at(slog.LevelError, "assertion"); len(got) != 1 || got[0].attrs["reason"] != err.Error() {
		t.Errorf("assertion errors logged = %v, want one whose reason is Rescan's error %q", got, err)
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
	short := shortWriter{}
	if err := copyWithStallGuard(func() {}, short, strings.NewReader("archive"), time.Minute); err == nil || err.Error() != "writing the archive file: short write" || !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("copyWithStallGuard() over a short write = %v, want the archive file's io.ErrShortWrite", err)
	}
}

// TestSelectionKeepsAVersionWhoseProbeAnswersNoVersion: an installed
// version whose binary answers something that is not a version did not
// answer the probe, as with an empty answer: selection skips the directory
// and nothing removes it. Only a different version is evidence of a
// replaced install.
func TestSelectionKeepsAVersionWhoseProbeAnswersNoVersion(t *testing.T) {
	env := newFakeEnv(t)
	prev := env.placeVersion(prevVersion)
	env.onProbe = func(bin string) ([]byte, error) {
		if filepath.Dir(bin) == prev {
			return []byte("warning: no settings at " + filepath.Join(env.root, "settings.json") + "\n"), nil
		}
		return env.probeAnswer(bin)
	}
	m := env.manager()

	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure() = %v, want the pinned install", err)
	}
	if got := m.Version(); got != pinnedVersion {
		t.Errorf("Version() = %q, want %q", got, pinnedVersion)
	}
	if !exists(prev) {
		t.Errorf("%s was removed; a probe answer that is not a version must leave it in place", prev)
	}
}

// shortWriter accepts one byte of each write and reports no error.
type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return min(len(p), 1), nil }
