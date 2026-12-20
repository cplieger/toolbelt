//go:build linux

package pin

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/filesafe"
)

// refusedForCustody reports whether err is a custody refusal.
func refusedForCustody(err error) bool {
	return errors.Is(err, filesafe.ErrNoCustody)
}

// depthOf is filesafe's Depth of dir: its physical components below "/".
func depthOf(t *testing.T, dir string) int {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.FieldsFunc(resolved, func(r rune) bool { return r == '/' }))
}

// groupOf is path's group id.
func groupOf(t *testing.T, path string) uint32 {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Gid
}

// TestEnsureDeletesNothingInATreeItRefuses pins that a refused tree is read-only
// for the whole operation: the partial sweep, the retention prune, the
// installation root and the state record are writes under Root, and running any
// of them in a tree the manager refuses would claim the authority the refusal
// disclaims. Both shapes are covered: the versions directory exists, and it does
// not yet, where the verdict judges its nearest existing ancestor.
func TestEnsureDeletesNothingInATreeItRefuses(t *testing.T) {
	t.Run("the versions directory exists", func(t *testing.T) {
		env := newFakeEnv(t)
		partial := env.placePartial("1.0.0")
		older := env.placeVersion("0.8.0")
		env.placeVersion(prevVersion)
		if err := os.Chmod(env.root, 0o777); err != nil {
			t.Fatalf("chmod the install root: %v", err)
		}
		m := env.manager()
		if err := m.Ensure(t.Context()); !refusedForCustody(err) {
			t.Fatalf("Ensure error = %v, want the custody refusal", err)
		}
		if _, err := m.Rescan(t.Context()); !refusedForCustody(err) {
			t.Fatalf("Rescan error = %v, want the custody refusal", err)
		}
		for _, dir := range []string{partial, older} {
			if !exists(dir) {
				t.Errorf("deleted %s inside a tree it refused", dir)
			}
		}
		if exists(env.statePath()) {
			t.Errorf("Ensure wrote %s inside a tree it refused", env.statePath())
		}
	})

	t.Run("the versions directory does not exist yet", func(t *testing.T) {
		env := newFakeEnv(t)
		if err := os.MkdirAll(env.root, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.Chmod(env.root, 0o777); err != nil {
			t.Fatalf("chmod the install root: %v", err)
		}
		if err := env.manager().Ensure(t.Context()); !refusedForCustody(err) {
			t.Fatalf("Ensure error = %v, want the custody refusal", err)
		}
		if exists(env.versionsRoot()) {
			t.Errorf("Ensure created %s inside a tree it refused", env.versionsRoot())
		}
		if exists(env.statePath()) {
			t.Errorf("Ensure wrote %s inside a tree it refused", env.statePath())
		}
	})
}

// TestEnsureRefusesAStickyInstallationRoot pins the difference between the
// installation root and its ancestors. Sticky restricts removal and renaming,
// never creation: on an ancestor that protects our own entry, but anyone able to
// create entries in the root can plant a complete-looking version directory.
func TestEnsureRefusesAStickyInstallationRoot(t *testing.T) {
	env := newFakeEnv(t)
	env.placeVersion(pinnedVersion)
	if err := os.Chmod(env.versionsRoot(), 0o777|os.ModeSticky); err != nil {
		t.Fatalf("chmod the installation root sticky and world-writable: %v", err)
	}
	err := filesafe.Trust{}.CheckCustody(env.versionsRoot(), true)
	if !refusedForCustody(err) || !strings.Contains(err.Error(), "sticky") {
		t.Fatalf("CheckCustody = %v, want a refusal that says why the sticky bit is not enough", err)
	}

	m := env.manager()
	if err := m.Ensure(t.Context()); !refusedForCustody(err) {
		t.Fatalf("Ensure error = %v, want the custody refusal", err)
	}
	if ready, _ := m.Ready(); ready {
		t.Error("Ready() = true through a sticky world-writable installation root")
	}
}

// TestFirstStartOnAStickySharedParentIsTrusted pins that the verdict on a first
// start judges the nearest existing directory as an ancestor before it creates
// the versions directory, which it then judges itself: judged as the
// installation root, a /tmp-shaped (1777) parent would refuse every first start.
func TestFirstStartOnAStickySharedParentIsTrusted(t *testing.T) {
	env := newFakeEnv(t)
	if err := os.MkdirAll(env.root, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.Chmod(env.root, os.ModeSticky|0o777); err != nil {
		t.Fatalf("chmod the shared parent: %v", err)
	}
	if exists(env.versionsRoot()) {
		t.Fatal("the installation root already exists, so this is not a first start")
	}
	if err := (filesafe.Trust{}).CheckCustody(env.root, true); !refusedForCustody(err) {
		t.Fatalf("CheckCustody(leafIsRoot) = %v, want a refusal: the installation root is never exempted", err)
	}
	if err := (filesafe.Trust{}).CheckCustody(env.root, false); err != nil {
		t.Fatalf("CheckCustody(ancestor) = %v, want nil: a sticky ancestor is exempt from the write question", err)
	}

	m := env.manager()
	if ok, err := m.Rescan(t.Context()); ok || !errors.Is(err, ErrNoVersion) {
		t.Fatalf("Rescan before the first install = (%v, %v), want (false, ErrNoVersion): nothing is installed yet", ok, err)
	}
	if err := m.custodyVerdict(); err != nil {
		t.Fatalf("custodyVerdict after Rescan = %v, want nil: the sticky parent is judged as an ancestor", err)
	}
	if !exists(env.versionsRoot()) || env.fetchCount() != 0 {
		t.Fatalf("after Rescan: versions directory exists %v, fetches %d, want it created with no fetch", exists(env.versionsRoot()), env.fetchCount())
	}
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if err := m.custodyVerdict(); err != nil {
		t.Errorf("custodyVerdict = %v, want nil on the first start", err)
	}
}

// TestNearestExistingStopsAtAPathItCannotExamine pins the verdict's start on a
// first install: it climbs past a path only when that path is absent. A path it
// cannot examine for another reason is the one judged, and refused, never its
// ancestor.
func TestNearestExistingStopsAtAPathItCannotExamine(t *testing.T) {
	m := newFakeEnv(t).manager()
	dir := t.TempDir()
	if got := m.nearestExisting(filepath.Join(dir, "absent", "deeper")); got != dir {
		t.Errorf("nearestExisting(an absent path) = %q, want its existing ancestor %q", got, dir)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	under := filepath.Join(file, "versions")
	if got := m.nearestExisting(under); got != under {
		t.Errorf("nearestExisting(a path under a file, which lstat refuses with ENOTDIR) = %q, want the path itself %q", got, under)
	}
	if err := (filesafe.Trust{}).CheckCustody(under, true); !refusedForCustody(err) {
		t.Errorf("CheckCustody(%q) = %v, want the refusal the verdict then records", under, err)
	}
}

// TestNewWiresTheDeclaredIdentities pins that Config.TrustedUIDs reaches the
// manager's trust set, read off the resolved set so it gates at any privilege:
// the end-to-end witness below needs root to hand the tree to another uid.
func TestNewWiresTheDeclaredIdentities(t *testing.T) {
	m := newFakeEnv(t).manager(func(c *Config) { c.TrustedUIDs = []int{3000} })
	if !slices.Equal(m.trust.UIDs, []int{3000}) {
		t.Fatalf("m.trust.UIDs = %v, want the declared [3000]", m.trust.UIDs)
	}
}

// TestDeclaringTheOwnerKeepsCustodyAndAvoidsAReinstall pins what TrustedUIDs is for:
// a tree another, already privileged user owns is refused until that user is
// declared, and once declared custody holds, so a restart reuses the install
// instead of downloading it again.
func TestDeclaringTheOwnerKeepsCustodyAndAvoidsAReinstall(t *testing.T) {
	const owner = 65501
	if os.Geteuid() != 0 {
		t.Skip("handing the tree to another uid needs root")
	}
	setup := func(t *testing.T) *fakeEnv {
		t.Helper()
		env := newFakeEnv(t)
		if err := os.Chown(env.root, owner, -1); err != nil {
			t.Fatalf("chown the install root: %v", err)
		}
		return env
	}

	t.Run("refused when nothing is declared", func(t *testing.T) {
		env := setup(t)
		m := env.manager()
		err := m.Ensure(t.Context())
		want := fmt.Sprintf("the installation root fails the custody check: filesafe: not under this process's exclusive control: the component at depth %d is owned by uid %d rather than the effective uid or root, so its permissions are that user's to change. If that user is already privileged on this host, declare the user as trusted",
			depthOf(t, env.root), owner)
		if !refusedForCustody(err) || err.Error() != want {
			t.Fatalf("Ensure error = %v, want the refusal %q", err, want)
		}
	})

	t.Run("refused under another declared user, with no hint", func(t *testing.T) {
		env := setup(t)
		m := env.manager(func(c *Config) { c.TrustedUIDs = []int{owner + 1} })
		err := m.Ensure(t.Context())
		want := fmt.Sprintf("the installation root fails the custody check: filesafe: not under this process's exclusive control: the component at depth %d is owned by uid %d rather than the effective uid or root, so its permissions are that user's to change",
			depthOf(t, env.root), owner)
		if !refusedForCustody(err) || err.Error() != want {
			t.Fatalf("Ensure error = %v, want the refusal %q", err, want)
		}
	})

	t.Run("declared: custody holds and a restart reuses the install", func(t *testing.T) {
		env := setup(t)
		trust := func(c *Config) { c.TrustedUIDs = []int{owner} }
		m := env.manager(trust)
		if err := m.Ensure(t.Context()); err != nil {
			t.Fatalf("Ensure with the owner declared: %v", err)
		}
		if ready, why := m.Ready(); !ready {
			t.Fatalf("Ready() = false (%s)", why)
		}
		first := env.fetchCount()
		if err := env.manager(trust).Ensure(t.Context()); err != nil {
			t.Fatalf("Ensure after a restart: %v", err)
		}
		if got := env.fetchCount(); got != first {
			t.Errorf("fetches went from %d to %d across a restart, want no reinstall", first, got)
		}
	})
}

// widenAtMove makes env change the extracted artifact as it is moved into the
// staged version directory: the extraction directory is never judged, so this is
// what another principal able to write it could leave there.
func widenAtMove(env *fakeEnv, widen func(path string) error) {
	env.onRename = func(oldpath, _ string) error {
		if strings.Contains(oldpath, stagePrefix) && filepath.Base(oldpath) == toolName {
			return widen(oldpath)
		}
		return nil
	}
}

// TestMoveArtifactRefusesToPublishAWritableArtifact pins the artifact rule at the
// move, the last point at which what the archive or the filesystem made of the
// artifact can be refused: the moved entry is judged where it then lies, before
// the staged gate runs it, and publish renames this inode into place.
func TestMoveArtifactRefusesToPublishAWritableArtifact(t *testing.T) {
	const refusal = "this package will not publish an artifact it executes that it cannot prove is private"
	t.Run("writable by its group", func(t *testing.T) {
		env := newFakeEnv(t)
		var gid uint32
		widenAtMove(env, func(path string) error {
			gid = groupOf(t, path)
			return os.Chmod(path, 0o775)
		})
		err := env.manager().Ensure(t.Context())
		want := fmt.Sprintf("artifact %s: %s: filesafe: not under this process's exclusive control: the entry is writable by gid %d", toolName, refusal, gid)
		if !refusedForCustody(err) || err.Error() != want {
			t.Fatalf("Ensure error = %v, want the move's refusal %q", err, want)
		}
		if ran := env.countCalls("probe ") + env.countCalls("assert "); ran != 0 {
			t.Errorf("%d staged commands ran, want none: the artifact was refused before it could run", ran)
		}
		if dirs := env.versionDirs(); len(dirs) != 0 {
			t.Errorf("installation root holds %v, want nothing published", dirs)
		}
	})
	t.Run("owned by another user", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("handing the artifact to another uid needs root")
		}
		env := newFakeEnv(t)
		widenAtMove(env, func(path string) error { return os.Chown(path, 4242, -1) })
		err := env.manager().Ensure(t.Context())
		want := "artifact " + toolName + ": " + refusal + ": filesafe: not under this process's exclusive control: the entry is owned by uid 4242 rather than the effective uid or root, so its permissions are that user's to change. If that user is already privileged on this host, declare the user as trusted"
		if !refusedForCustody(err) || err.Error() != want {
			t.Fatalf("Ensure error = %v, want the move's refusal %q", err, want)
		}
		if ran := env.countCalls("probe ") + env.countCalls("assert "); ran != 0 {
			t.Errorf("%d staged commands ran, want none: the artifact was refused before it could run", ran)
		}
	})
}

// widenAtSentinelSync makes env run widen on the staged sentinel when it is
// synced, after the move and before assemble judges the staged directory.
func widenAtSentinelSync(env *fakeEnv, widen func(sentinel string) error) {
	env.onSync = func(path string) error {
		if filepath.Base(path) == sentinelName && strings.Contains(path, stagePrefix) {
			return widen(path)
		}
		return nil
	}
}

// TestPublishRefusesAVersionDirectoryTheFilesystemWidened pins assemble's gate on
// the two entries it creates itself. A filesystem may store a wider mode than
// requested (an inherited NFSv4 ACE on OpenZFS), and a published directory
// selection refuses would make every start reinstall while reporting success.
func TestPublishRefusesAVersionDirectoryTheFilesystemWidened(t *testing.T) {
	env := newFakeEnv(t)
	var gid uint32
	widenAtSentinelSync(env, func(sentinel string) error {
		gid = groupOf(t, filepath.Dir(sentinel))
		return os.Chmod(filepath.Dir(sentinel), 0o777)
	})
	err := env.manager().Ensure(t.Context())
	want := fmt.Sprintf("refusing to publish the staged version directory, which selection would never activate, because the directory itself fails the custody check: filesafe: not under this process's exclusive control: the entry is writable by gid %d", gid)
	if !refusedForCustody(err) || err.Error() != want {
		t.Fatalf("Ensure error = %v, want assemble's refusal of the version directory %q", err, want)
	}
	if dirs := env.versionDirs(); len(dirs) != 0 {
		t.Errorf("installation root holds %v, want nothing published", dirs)
	}
}

// TestPublishRefusesAWidenedSentinel pins the same gate on the sentinel, which
// says the directory is complete: a principal who can rewrite it can mark a
// half-populated directory ready.
func TestPublishRefusesAWidenedSentinel(t *testing.T) {
	env := newFakeEnv(t)
	widenAtSentinelSync(env, func(sentinel string) error { return os.Chmod(sentinel, 0o606) })
	err := env.manager().Ensure(t.Context())
	want := "refusing to publish the staged version directory, which selection would never activate, because an entry in it (" + sentinelName + ") fails the custody check: filesafe: not under this process's exclusive control: the entry is writable by everyone"
	if !refusedForCustody(err) || err.Error() != want {
		t.Fatalf("Ensure error = %v, want assemble's refusal naming the sentinel %q", err, want)
	}
	if dirs := env.versionDirs(); len(dirs) != 0 {
		t.Errorf("installation root holds %v, want nothing published", dirs)
	}
}

// TestRescanRefusesATreeThatLostCustody pins that Rescan judges custody itself: a
// tree re-permissioned after a clean start is refused, and the version this
// process installed there is no longer activated.
func TestRescanRefusesATreeThatLostCustody(t *testing.T) {
	env := newFakeEnv(t)
	m := env.manager()
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if err := os.Chmod(env.root, 0o777); err != nil {
		t.Fatalf("chmod the install root: %v", err)
	}
	ok, err := m.Rescan(t.Context())
	if ok || !refusedForCustody(err) {
		t.Fatalf("Rescan = (%v, %v), want (false, the custody refusal)", ok, err)
	}
	if ready, why := m.Ready(); ready || why != ReasonUnavailable {
		t.Errorf("Ready() = (%v, %v), want (false, %v)", ready, why, ReasonUnavailable)
	}
}

// TestARefusedTreeExecutesNoPlacedVersion pins that trust is judged before any
// probe: selection and retention never run a binary from a directory in a tree
// custody refused, through Ensure or through Rescan.
func TestARefusedTreeExecutesNoPlacedVersion(t *testing.T) {
	env := newFakeEnv(t)
	planted := env.placeVersion(prevVersion)
	if err := os.Chmod(env.root, 0o777); err != nil {
		t.Fatalf("chmod the install root: %v", err)
	}
	m := env.manager()
	if err := m.Ensure(t.Context()); !refusedForCustody(err) {
		t.Fatalf("Ensure error = %v, want the custody refusal", err)
	}
	if _, err := m.Rescan(t.Context()); !refusedForCustody(err) {
		t.Fatalf("Rescan error = %v, want the custody refusal", err)
	}
	if got := env.countCalls("probe " + filepath.Join(planted, toolName)); got != 0 {
		t.Errorf("the placed artifact was executed %d times in a tree custody refused", got)
	}
}

// TestFinishDoesNotMutateATreeWhoseVerdictFlippedMidOperation pins that a refusal
// found during an operation ends it: the verdict is clean at the start, so
// selection picks the placed predecessor, then refused by the install's own
// check. Nothing selected before the flip runs or serves: no assertion executes
// against it, no version is active, and finish writes nothing, neither the
// links, their stray sweep nor the state record.
func TestFinishDoesNotMutateATreeWhoseVerdictFlippedMidOperation(t *testing.T) {
	env := newFakeEnv(t)
	env.placeVersion("1.0.0")
	flipped := false
	env.onProbe = func(bin string) ([]byte, error) {
		if !flipped {
			flipped = true
			if err := os.Chmod(env.root, 0o777); err != nil {
				return nil, err
			}
		}
		return env.probeAnswer(bin)
	}
	stray := filepath.Join(env.root, testLinkDir, "toolkit-legacy")
	if err := os.MkdirAll(filepath.Dir(stray), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.Symlink(filepath.Join(env.versionDir("0.8.0"), "toolkit-legacy"), stray); err != nil {
		t.Fatalf("Symlink(%s): %v", stray, err)
	}
	m := env.manager()

	if err := m.Ensure(t.Context()); !refusedForCustody(err) {
		t.Fatalf("Ensure error = %v, want the install's custody refusal", err)
	}
	if m.custodyVerdict() == nil {
		t.Fatal("the fixture did not flip the verdict")
	}
	if got := m.Version(); got != "" {
		t.Errorf("Version() = %q, want none: a refusal ends the operation before activation", got)
	}
	if ready, why := m.Ready(); ready || why != ReasonUnavailable {
		t.Errorf("Ready() = (%v, %v), want (false, %v)", ready, why, ReasonUnavailable)
	}
	if got := env.countCalls("assert "); got != 0 {
		t.Errorf("%d assertions ran after the install's custody refusal, want none", got)
	}
	if exists(filepath.Join(env.root, testLinkDir, toolName)) {
		t.Error("the convenience link was published in a tree the operation refused to change")
	}
	if !exists(stray) {
		t.Error("the stray-link sweep retracted a link in a tree the operation refused to change")
	}
	if exists(env.statePath()) {
		t.Error("the state record was written in a tree the operation refused to change")
	}
}

// TestAnUncontrolledTreeIsWarnedAbout pins the verdict's log line, the only place
// an operator learns that a sentinel in this tree is no longer evidence, and its
// absence on a clean tree. 0707 grants everyone write and the group nothing, so
// the tree is shared whatever uid or gid runs the test.
func TestAnUncontrolledTreeIsWarnedAbout(t *testing.T) {
	logs := captureLogs(t)
	env := newFakeEnv(t)
	if err := os.MkdirAll(env.versionsRoot(), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.Chmod(env.versionsRoot(), 0o707); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	shared := env.manager()
	shared.checkCustody()
	if shared.custodyVerdict() == nil {
		t.Fatal("custodyVerdict is nil on a tree everyone can write")
	}
	want := filepath.Base(env.versionsRoot())
	if got := logs.at(slog.LevelWarn, "root"); len(got) != 1 || got[0].attrs["root"] != want {
		t.Fatalf("Warn records naming the installation root = %v, want one naming %s relative to Root", got, want)
	}
	if got := logs.mentioning(env.root); len(got) != 0 {
		t.Errorf("records naming the server path %s = %v, want none: the verdict's text names the tree", env.root, got)
	}

	clean := newFakeEnv(t)
	if err := os.MkdirAll(clean.versionsRoot(), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	private := clean.manager()
	private.checkCustody()
	if err := private.custodyVerdict(); err != nil {
		t.Fatalf("custodyVerdict = %v, want nil on a private tree", err)
	}
	if got := logs.at(slog.LevelWarn, "root"); len(got) != 1 {
		t.Errorf("Warn records naming the installation root = %v, want none added by a private tree", got)
	}
}
