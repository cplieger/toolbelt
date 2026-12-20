//go:build linux

package pin

import (
	"context"
	"errors"
	"fmt"
	"io"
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
// directory, never in the extraction directory, which is not judged. The move
// comes first, so what runs is what the custody checks judged.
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
		if !strings.Contains(c, stagePrefix) || !(strings.HasPrefix(c, "probe ") || strings.HasPrefix(c, "assert ")) {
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

// TestAStagedDirectoryThatFailsCustodyRunsNothing pins the custody check on the
// staged version directory and every directory above it, before the artifact is
// moved there and run. A refusal of the installation root itself ends the
// operation, as at the install's start: the older version it picked is not
// activated. A refusal below it refuses the install alone.
func TestAStagedDirectoryThatFailsCustodyRunsNothing(t *testing.T) {
	t.Run("the installation root changed during the download", func(t *testing.T) {
		env := newFakeEnv(t)
		env.placeVersion(prevVersion)
		env.onFetch = func(dst io.Writer) error {
			if err := os.Chmod(env.versionsRoot(), 0o777); err != nil {
				return err
			}
			_, err := dst.Write(env.archive)
			return err
		}
		m := env.manager()
		err := m.Ensure(t.Context())
		want := fmt.Sprintf("the installation root fails the custody check: filesafe: not under this process's exclusive control: the directory at depth %d, mode 0777, can be modified by gid %d", depthOf(t, env.versionsRoot()), groupOf(t, env.versionsRoot()))
		if !refusedForCustody(err) || err.Error() != want {
			t.Fatalf("Ensure error = %v, want the installation root's refusal %q", err, want)
		}
		if m.custodyVerdict() == nil {
			t.Error("the refusal was not recorded as the operation's verdict")
		}
		if got := m.Version(); got != "" {
			t.Errorf("Version() = %q, want none: the refusal ends the operation", got)
		}
		for _, c := range env.called() {
			if strings.Contains(c, stagePrefix) && (strings.HasPrefix(c, "probe ") || strings.HasPrefix(c, "assert ")) {
				t.Errorf("staged command %q ran, want none in a tree the install refused", c)
			}
		}
	})

	for name, widen := range map[string]func(stage *stageTree) string{
		"the staged version directory": func(stage *stageTree) string { return stage.versionDir },
		"the staging tree":             func(stage *stageTree) string { return stage.root },
	} {
		t.Run(name, func(t *testing.T) {
			env := newFakeEnv(t)
			m := env.manager()
			m.checkCustody()
			if err := m.custodyVerdict(); err != nil {
				t.Fatalf("custodyVerdict = %v, want a clean tree", err)
			}
			stage, err := m.newStage()
			if err != nil {
				t.Fatalf("newStage: %v", err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(stage.root) })
			dir := widen(stage)
			if err := os.Chmod(dir, 0o777); err != nil {
				t.Fatalf("chmod %s: %v", name, err)
			}
			_, err = m.stageArtifact(stage)
			want := fmt.Sprintf("refusing to run the staged artifact, because the staged version directory fails the custody check: filesafe: not under this process's exclusive control: the directory at depth %d, mode 0777, can be modified by gid %d", depthOf(t, dir), groupOf(t, dir))
			if !refusedForCustody(err) || err.Error() != want {
				t.Fatalf("stageArtifact error = %v, want %q", err, want)
			}
			if err := m.custodyVerdict(); err != nil {
				t.Errorf("custodyVerdict = %v, want nil: the installation root still passes", err)
			}
		})
	}
}

// TestAFirstStartJudgesTheVersionsDirectoryBeforeActingOnIt pins the first
// start's verdict: the nearest existing ancestor clears only the creation of
// the versions directory, and that directory is judged itself before anything
// lists, sweeps or writes under Root. The fixture plants a symlink at the
// versions directory's name right after the first look found nothing there,
// the race another account wins under a sticky shared parent; its target is
// writable by everyone and holds a directory the partial sweep would remove.
func TestAFirstStartJudgesTheVersionsDirectoryBeforeActingOnIt(t *testing.T) {
	for name, run := range map[string]func(m *Manager, ctx context.Context) error{
		"Ensure": func(m *Manager, ctx context.Context) error { return m.Ensure(ctx) },
		"Rescan": func(m *Manager, ctx context.Context) error { _, err := m.Rescan(ctx); return err },
	} {
		t.Run(name, func(t *testing.T) {
			env := newFakeEnv(t)
			if err := os.MkdirAll(env.root, 0o755); err != nil {
				t.Fatal(err)
			}
			victim := t.TempDir()
			if err := os.Chmod(victim, 0o777); err != nil {
				t.Fatal(err)
			}
			kept := filepath.Join(victim, "1.0.0")
			if err := os.Mkdir(kept, 0o755); err != nil {
				t.Fatal(err)
			}
			m := env.manager()
			planted := false
			m.lstat = func(path string) (fs.FileInfo, error) {
				if path == env.versionsRoot() && !planted {
					planted = true
					if err := os.Symlink(victim, path); err != nil {
						return nil, err
					}
					return nil, &fs.PathError{Op: "lstat", Path: path, Err: syscall.ENOENT}
				}
				return os.Lstat(path)
			}
			listed := 0
			m.readDir = func(path string) ([]fs.DirEntry, error) {
				listed++
				return os.ReadDir(path)
			}

			err := run(m, t.Context())
			want := fmt.Sprintf("the installation root fails the custody check: filesafe: not under this process's exclusive control: the directory at depth %d, mode 0777, can be modified by gid %d", depthOf(t, victim), groupOf(t, victim))
			if !refusedForCustody(err) || err.Error() != want {
				t.Fatalf("%s error = %v, want the versions directory's own refusal %q", name, err, want)
			}
			if !planted {
				t.Fatal("the fixture never planted the symlink")
			}
			if listed != 0 {
				t.Errorf("%d listings ran, want none under a refused versions directory", listed)
			}
			if !exists(kept) {
				t.Errorf("%s removed %s through the planted symlink", name, kept)
			}
			if exists(env.statePath()) {
				t.Errorf("%s wrote %s for a versions directory it refused", name, env.statePath())
			}
		})
	}
}

// TestAFirstStartThatCannotCreateTheVersionsDirectoryActsOnNothing pins the
// other end of that verdict: when the directory cannot be created, the failure
// is the verdict, so nothing is listed, fetched or written under Root, and the
// error names no path. A regular file the first look did not see stands in for
// what blocks the creation.
func TestAFirstStartThatCannotCreateTheVersionsDirectoryActsOnNothing(t *testing.T) {
	env := newFakeEnv(t)
	if err := os.MkdirAll(env.root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.versionsRoot(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := env.manager()
	m.lstat = func(path string) (fs.FileInfo, error) {
		if path == env.versionsRoot() {
			return nil, &fs.PathError{Op: "lstat", Path: path, Err: syscall.ENOENT}
		}
		return os.Lstat(path)
	}
	listed := 0
	m.readDir = func(path string) ([]fs.DirEntry, error) {
		listed++
		return os.ReadDir(path)
	}

	err := m.Ensure(t.Context())
	if err == nil || !strings.HasPrefix(err.Error(), "creating the installation root: ") || strings.Contains(err.Error(), env.root) {
		t.Fatalf("Ensure error = %v, want the creation's failure, naming no path", err)
	}
	if listed != 0 || env.fetchCount() != 0 {
		t.Errorf("listings = %d, fetches = %d, want none: the versions directory was never judged", listed, env.fetchCount())
	}
	if exists(env.statePath()) {
		t.Errorf("Ensure wrote %s although the versions directory was never judged", env.statePath())
	}
	if ready, why := m.Ready(); ready || why != ReasonUnavailable {
		t.Errorf("Ready() = (%v, %v), want (false, %v)", ready, why, ReasonUnavailable)
	}
}

// TestAVersionWhoseListingLacksItsPrimaryIsNotProbed pins that the probe runs
// only a primary the custody listing judged: one the listing does not hold,
// although the scan found it, is an inspection failure, so the directory is
// kept and nothing in it runs.
func TestAVersionWhoseListingLacksItsPrimaryIsNotProbed(t *testing.T) {
	env := newFakeEnv(t)
	dir := env.placeVersion(pinnedVersion)
	m := env.manager()
	m.readDir = func(path string) ([]fs.DirEntry, error) {
		entries, err := os.ReadDir(path)
		if path == dir {
			entries = slices.DeleteFunc(entries, func(e fs.DirEntry) bool { return e.Name() == toolName })
		}
		return entries, err
	}

	ok, err := m.Rescan(t.Context())
	if ok || !errors.Is(err, errPrimaryUnlisted) || strings.Contains(err.Error(), env.root) {
		t.Fatalf("Rescan = (%v, %v), want (false, the inspection failure), naming no path", ok, err)
	}
	if got := env.countCalls("probe "); got != 0 {
		t.Errorf("%d probes ran, want none: the primary was not among the entries judged", got)
	}
	if !exists(dir) {
		t.Errorf("Rescan removed %s, which it could not inspect", dir)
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
