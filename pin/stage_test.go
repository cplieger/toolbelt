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

// TestAStagedDirectoryThatFailsCustodyRunsNothing pins the custody checks around
// staging: the installation root is judged again after the download, before the
// first staging write, and the staged version directory with every directory
// above it before the artifact is moved there and run. A refusal of the
// installation root itself ends the operation, as at the install's start: the
// older version it picked is not activated. A refusal below it refuses the
// install alone.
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
			if strings.Contains(c, stagePrefix) {
				t.Errorf("call %q touched a staging tree, want none after the refusal", c)
			}
		}
		if got := env.countCalls("assert "); got != 0 {
			t.Errorf("%d assertions ran, want none: the refusal ends the operation", got)
		}
	})

	t.Run("the installation root before staging", func(t *testing.T) {
		env := newFakeEnv(t)
		m := env.manager()
		m.checkCustody()
		if err := os.Chmod(env.versionsRoot(), 0o777); err != nil {
			t.Fatal(err)
		}
		_, err := m.newStage()
		want := fmt.Sprintf("the installation root fails the custody check: filesafe: not under this process's exclusive control: the directory at depth %d, mode 0777, can be modified by gid %d", depthOf(t, env.versionsRoot()), groupOf(t, env.versionsRoot()))
		if !refusedForCustody(err) || err.Error() != want {
			t.Fatalf("newStage error = %v, want %q", err, want)
		}
		if m.custodyVerdict() == nil {
			t.Error("the refusal was not recorded as the operation's verdict")
		}
		if names := dirNames(t, env.versionsRoot()); len(names) != 0 {
			t.Errorf("the installation root holds %v, want no staging tree created", names)
		}
	})

	const stagedRefusal = "refusing to run the staged artifact, because the staged version directory fails the custody check"
	for name, tc := range map[string]struct {
		widen    func(env *fakeEnv, stage *stageTree) string
		lead     string
		terminal bool
	}{
		"the staged version directory": {
			widen: func(_ *fakeEnv, stage *stageTree) string { return stage.versionDir },
			lead:  stagedRefusal,
		},
		"the staging tree": {
			widen: func(_ *fakeEnv, stage *stageTree) string { return stage.root },
			lead:  stagedRefusal,
		},
		"the installation root": {
			widen:    func(env *fakeEnv, _ *stageTree) string { return env.versionsRoot() },
			lead:     "the installation root fails the custody check",
			terminal: true,
		},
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
			dir := tc.widen(env, stage)
			if err := os.Chmod(dir, 0o777); err != nil {
				t.Fatalf("chmod %s: %v", name, err)
			}
			_, err = m.stageArtifact(stage)
			want := fmt.Sprintf("%s: filesafe: not under this process's exclusive control: the directory at depth %d, mode 0777, can be modified by gid %d", tc.lead, depthOf(t, dir), groupOf(t, dir))
			if !refusedForCustody(err) || err.Error() != want {
				t.Fatalf("stageArtifact error = %v, want %q", err, want)
			}
			if verdict := m.custodyVerdict(); (verdict != nil) != tc.terminal {
				t.Errorf("custodyVerdict = %v, want a recorded refusal: %v", verdict, tc.terminal)
			}
		})
	}
}

// TestAFirstStartJudgesTheVersionsDirectoryBeforeActingOnIt pins the first
// start's verdict: the nearest existing ancestor clears only the creation of
// the versions directory, through that ancestor, before anything lists, sweeps
// or writes under Root. The fixture plants a symlink at the versions
// directory's name right after the first look found nothing there, the race
// another account wins under a sticky shared parent; its target holds a
// directory the partial sweep would remove, and the creation refuses to follow
// the symlink out of the ancestor.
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
			if err == nil || !strings.HasPrefix(err.Error(), "creating the installation root: ") || strings.Contains(err.Error(), env.root) {
				t.Fatalf("%s error = %v, want the creation's refusal, naming no path", name, err)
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

// TestAFirstStartCreatesNothingThroughAPlantedName pins how a first start
// creates the versions directory: each missing directory is made by pin and
// entered only then, from the nearest existing ancestor it judged, so a missing
// component another account plants as a symlink on the way is refused, never
// followed, whether it points outside that ancestor or at a directory inside it
// only the server can write. The fixture plants it right after the first look
// found nothing at Root.
func TestAFirstStartCreatesNothingThroughAPlantedName(t *testing.T) {
	// Each case returns the link's text and the directory it reaches.
	for name, target := range map[string]func(t *testing.T, env *fakeEnv) (link, dest string){
		"outside the ancestor": func(t *testing.T, _ *fakeEnv) (string, string) {
			dir := t.TempDir()
			return dir, dir
		},
		"inside the ancestor": func(t *testing.T, env *fakeEnv) (string, string) {
			dir := filepath.Join(env.root, "server-only")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			// Relative, so an os.Root on the ancestor would follow it.
			return "server-only", dir
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newFakeEnv(t)
			link, dest := target(t, env)
			root := filepath.Join(env.root, "tools")
			m := env.manager(func(c *Config) { c.Root = root })
			planted := false
			m.lstat = func(path string) (fs.FileInfo, error) {
				if path == root && !planted {
					planted = true
					if err := os.Symlink(link, root); err != nil {
						return nil, err
					}
					return nil, &fs.PathError{Op: "lstat", Path: path, Err: syscall.ENOENT}
				}
				return os.Lstat(path)
			}

			err := m.Ensure(t.Context())
			if !planted {
				t.Fatal("the fixture never planted the symlink")
			}
			if names := dirNames(t, dest); len(names) != 0 {
				t.Errorf("the planted symlink's target holds %v, want nothing created through it", names)
			}
			if !errors.Is(err, fs.ErrExist) || !strings.HasPrefix(err.Error(), "creating the installation root: ") || strings.Contains(err.Error(), env.root) {
				t.Errorf("Ensure error = %v, want the creation's refusal of the planted name, matching fs.ErrExist and naming no path", err)
			}
			if env.fetchCount() != 0 {
				t.Errorf("fetches = %d, want none", env.fetchCount())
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
