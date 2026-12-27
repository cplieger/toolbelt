package pin

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestTheStagedGateRunsOnlyTheMovedArtifact pins where the staged probe and the
// required assertions run: on the artifact moved into the staged version
// directory, never in the extraction directory.
func TestTheStagedGateRunsOnlyTheMovedArtifact(t *testing.T) {
	env := newFakeEnv(t)
	if err := env.manager().Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	calls := env.called()
	moved := slices.IndexFunc(calls, func(c string) bool {
		return strings.HasPrefix(c, "rename ") && strings.HasSuffix(c, string(filepath.Separator)+filepath.Join(stageVersionDir, toolName))
	})
	if moved < 0 {
		t.Fatalf("calls %v hold no move of the artifact into the staged version directory", calls)
	}
	staged := 0
	for i, c := range calls {
		if !strings.Contains(c, stagePrefix) || (!strings.HasPrefix(c, "probe ") && !strings.HasPrefix(c, "assert ")) {
			continue
		}
		staged++
		if i < moved || !strings.HasSuffix(c, string(filepath.Separator)+filepath.Join(stageVersionDir, toolName)) {
			t.Errorf("staged command %q ran at call %d, want it on the moved artifact after the move (call %d)", c, i, moved)
		}
	}
	if staged != 2 {
		t.Errorf("%d staged commands ran, want the probe and the required assertion", staged)
	}
}

// TestAFirstStartThatCannotCreateTheVersionsDirectoryActsOnNothing pins that a
// versions directory that cannot be made is the operation's answer: nothing is
// listed, fetched or written under Root, and the error names no path.
func TestAFirstStartThatCannotCreateTheVersionsDirectoryActsOnNothing(t *testing.T) {
	env := newFakeEnv(t)
	if err := os.MkdirAll(env.root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.versionsRoot(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := env.manager()
	listed := 0
	m.readDir = func(path string) ([]fs.DirEntry, error) {
		listed++
		return os.ReadDir(path)
	}

	for name, run := range map[string]func() error{
		"Ensure": func() error { return m.EnsureWithRetry(t.Context()) },
		"Rescan": func() error { _, err := m.Rescan(t.Context()); return err },
	} {
		err := run()
		if !errors.Is(err, syscall.ENOTDIR) || !strings.HasPrefix(err.Error(), "creating the installation root: ") || strings.Contains(err.Error(), env.root) {
			t.Fatalf("%s error = %v, want the creation's failure, naming no path", name, err)
		}
		if listed != 0 || env.fetchCount() != 0 {
			t.Errorf("%s: listings = %d, fetches = %d, want none", name, listed, env.fetchCount())
		}
		if ready, why := m.Ready(); ready || why != ReasonUnavailable {
			t.Errorf("%s: Ready() = (%v, %v), want (false, %v)", name, ready, why, ReasonUnavailable)
		}
	}
}

// TestExecRunnerTellsAStartFailureFromARunFailure pins the production runner's
// one distinction selection relies on: a command that never started is a
// [startError] whatever its cause, a deadline passed before the start included,
// and one that started and failed is not.
func TestExecRunnerTellsAStartFailureFromARunFailure(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("no POSIX shell available: %v", err)
	}
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	tests := map[string]struct {
		ctx       context.Context
		cmd       *command
		unstarted bool
	}{
		"an absent program":                  {t.Context(), &command{Path: filepath.Join(t.TempDir(), "nope"), Timeout: time.Second}, true},
		"a deadline passed before the start": {expired, &command{Path: sh, Args: []string{"-c", "true"}, Timeout: time.Second}, true},
		"a non-zero exit":                    {t.Context(), &command{Path: sh, Args: []string{"-c", "exit 3"}, Timeout: time.Second}, false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := execRunner(tc.ctx, tc.cmd)
			if _, unstarted := errors.AsType[*startError](err); err == nil || unstarted != tc.unstarted {
				t.Errorf("execRunner error = %v, want an error that is a start failure: %v", err, tc.unstarted)
			}
		})
	}
}

// TestTheMovedArtifactIsJudgedWhereItLies pins that the artifact's type is read
// again after the move: what the extraction directory held when it was first
// read proves nothing, since that directory is never judged. The fixture
// replaces the extracted artifact with a directory just before the move.
func TestTheMovedArtifactIsJudgedWhereItLies(t *testing.T) {
	env := newFakeEnv(t)
	env.onRename = func(oldpath, _ string) error {
		if !strings.Contains(oldpath, stagePrefix) || filepath.Base(oldpath) != toolName {
			return nil
		}
		if err := os.Remove(oldpath); err != nil {
			return err
		}
		return os.Mkdir(oldpath, 0o755)
	}
	err := env.manager().Ensure(t.Context())
	if want := "artifact " + toolName + ": not executable, or a symlink into the staging tree"; err == nil || err.Error() != want {
		t.Fatalf("Ensure error = %v, want the moved entry's refusal %q", err, want)
	}
	if ran := env.countCalls("probe ") + env.countCalls("assert "); ran != 0 {
		t.Errorf("%d staged commands ran, want none", ran)
	}
}
