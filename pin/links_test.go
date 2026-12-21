//go:build linux

package pin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/filesafe"
)

// A release that ships five binaries at one version and only its primary at the
// next, the shape of a sidecar set an earlier installer linked and pin installs
// none of.
const (
	shrinkWideVersion   = "2.37.1"
	shrinkNarrowVersion = "3.0.0"
	shrinkArtifactDir   = "toolkit/bin"
	toolExtra           = "toolkit-term"
	toolAlias           = "tk"
	toolAliasChat       = "tkchat"
)

// shrinkRelease is the primary profile with its own ArtifactDir.
func shrinkRelease() Config {
	r := toolRelease()
	r.ArtifactDir = shrinkArtifactDir
	return r
}

// newShrinkEnv is a volume an earlier installer left with the five-binary release
// active: its version directory complete and a link to each binary in LinkDir.
// plant runs first, and a name it fills gets no link.
func newShrinkEnv(t *testing.T, plant func(env *fakeEnv, linkDir string)) *fakeEnv {
	t.Helper()
	env := newEnv(t, shrinkRelease(), nil)
	linkDir := filepath.Join(env.root, testLinkDir)
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", linkDir, err)
	}
	if plant != nil {
		plant(env, linkDir)
	}
	dir := env.placeVersion(shrinkWideVersion, toolName, toolSidecar, toolExtra, toolAlias, toolAliasChat)
	for _, name := range []string{toolName, toolSidecar, toolExtra, toolAlias, toolAliasChat} {
		link := filepath.Join(linkDir, name)
		if _, err := os.Lstat(link); err == nil {
			continue
		}
		if err := os.Symlink(filepath.Join(dir, name), link); err != nil {
			t.Fatalf("Symlink(%s): %v", link, err)
		}
	}
	return env
}

// shrinkTo pins env to the one-binary release and runs Ensure on it.
func shrinkTo(t *testing.T, env *fakeEnv, mutate ...func(*Config)) error {
	t.Helper()
	archive := buildZip(t, map[string]zipEntry{
		shrinkArtifactDir + "/" + toolName: {body: fakeBinaryBody(shrinkNarrowVersion), mode: 0o755},
	})
	env.useArchive(archive)
	mutate = append([]func(*Config){func(c *Config) { c.Version = shrinkNarrowVersion }}, mutate...)
	return env.manager(mutate...).Ensure(t.Context())
}

// TestConvenienceLinksRetractWhatADroppedReleaseNoLongerShips pins retraction on
// ownership rather than on configured names. pin links only the primary, and the
// links an earlier installer published for four sidecars into this tree must go:
// left in place they dangle once retention prunes their version. An entry of
// another shape, at one of those names or anywhere else, is never touched.
func TestConvenienceLinksRetractWhatADroppedReleaseNoLongerShips(t *testing.T) {
	t.Run("own links of dropped artifacts are retracted", func(t *testing.T) {
		env := newShrinkEnv(t, nil)
		linkDir := filepath.Join(env.root, testLinkDir)
		dropped := []string{toolSidecar, toolExtra, toolAlias, toolAliasChat}

		if err := shrinkTo(t, env); err != nil {
			t.Fatalf("Ensure %s: %v", shrinkNarrowVersion, err)
		}
		if got, want := readLink(t, filepath.Join(linkDir, toolName)), filepath.Join(env.versionDir(shrinkNarrowVersion), toolName); got != want {
			t.Errorf("%s -> %q, want %q", toolName, got, want)
		}
		for _, name := range dropped {
			if _, err := os.Lstat(filepath.Join(linkDir, name)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("Lstat(%s) error = %v, want not-exist: %s ships no %s", name, err, shrinkNarrowVersion, name)
			}
		}
	})

	// Config validation accepts these spellings of the same directory, and every other
	// link operation resolves them, so the retraction must too.
	for form, spelled := range map[string]string{
		"a trailing slash": testLinkDir + "/",
		"a dot prefix":     "./" + testLinkDir,
	} {
		t.Run("own links are retracted with LinkDir spelled with "+form, func(t *testing.T) {
			env := newShrinkEnv(t, nil)
			linkDir := filepath.Join(env.root, testLinkDir)

			if err := shrinkTo(t, env, func(c *Config) { c.LinkDir = spelled }); err != nil {
				t.Fatalf("Ensure %s: %v", shrinkNarrowVersion, err)
			}
			for _, name := range []string{toolSidecar, toolExtra, toolAlias, toolAliasChat} {
				if _, err := os.Lstat(filepath.Join(linkDir, name)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("Lstat(%s) error = %v, want not-exist: %s ships no %s", name, err, shrinkNarrowVersion, name)
				}
			}
		})
	}

	t.Run("an own link that already dangles is retracted", func(t *testing.T) {
		env := newShrinkEnv(t, nil)
		linkDir := filepath.Join(env.root, testLinkDir)
		const pruned = "toolkit-legacy"
		dangling := filepath.Join(linkDir, pruned)
		if err := os.Symlink(filepath.Join(env.versionsRoot(), "1.0.0", pruned), dangling); err != nil {
			t.Fatalf("Symlink(%s): %v", dangling, err)
		}

		if err := shrinkTo(t, env); err != nil {
			t.Fatalf("Ensure %s: %v", shrinkNarrowVersion, err)
		}
		if _, err := os.Lstat(dangling); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Lstat(%s) error = %v, want not-exist: it points into a version retention already pruned", dangling, err)
		}
	})

	t.Run("foreign entries are left alone", func(t *testing.T) {
		const userFile = "a user's own tk\n"
		otherTarget := filepath.Join("/opt", "other", toolAliasChat)
		elsewhereTarget := filepath.Join("/opt", "elsewhere", toolName+versionsSuffix, shrinkWideVersion, toolExtra)
		var renamedTarget string
		env := newShrinkEnv(t, func(env *fakeEnv, linkDir string) {
			if err := os.WriteFile(filepath.Join(linkDir, toolAlias), []byte(userFile), 0o755); err != nil {
				t.Fatalf("WriteFile(%s): %v", toolAlias, err)
			}
			if err := os.Symlink(otherTarget, filepath.Join(linkDir, toolAliasChat)); err != nil {
				t.Fatalf("Symlink(%s): %v", toolAliasChat, err)
			}
			// Into this manager's own tree, but at a name its links never carry.
			renamedTarget = filepath.Join(env.versionDir(shrinkWideVersion), toolName)
			if err := os.Symlink(renamedTarget, filepath.Join(linkDir, "toolkit-old")); err != nil {
				t.Fatalf("Symlink(toolkit-old): %v", err)
			}
			// This manager's shape at its own name, but under another root's versions directory.
			if err := os.Symlink(elsewhereTarget, filepath.Join(linkDir, toolExtra)); err != nil {
				t.Fatalf("Symlink(%s): %v", toolExtra, err)
			}
		})
		linkDir := filepath.Join(env.root, testLinkDir)

		if err := shrinkTo(t, env); err != nil {
			t.Fatalf("Ensure %s: %v", shrinkNarrowVersion, err)
		}
		got, err := os.ReadFile(filepath.Join(linkDir, toolAlias))
		switch fi, lerr := os.Lstat(filepath.Join(linkDir, toolAlias)); {
		case lerr != nil:
			t.Errorf("the user's regular file %s is gone: %v", toolAlias, lerr)
		case !fi.Mode().IsRegular() || err != nil || string(got) != userFile:
			t.Errorf("the user's %s is now mode %v holding %q (%v), want the regular file %q", toolAlias, fi.Mode(), got, err, userFile)
		}
		for name, want := range map[string]string{
			toolAliasChat: otherTarget,
			"toolkit-old": renamedTarget,
			toolExtra:     elsewhereTarget,
		} {
			if got := readLink(t, filepath.Join(linkDir, name)); got != want {
				t.Errorf("foreign %s -> %q, want it untouched at %q", name, got, want)
			}
		}
		if _, err := os.Lstat(filepath.Join(linkDir, toolSidecar)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Lstat(%s) error = %v, want not-exist: a foreign neighbour must not stop the retraction", toolSidecar, err)
		}
	})

	t.Run("link text is judged by the path it names, not its spelling", func(t *testing.T) {
		env := newShrinkEnv(t, nil)
		linkDir := filepath.Join(env.root, testLinkDir)
		// via is a symlinked directory, so the ".." after it climbs out of the place the
		// text appears to name.
		via := filepath.Join(filepath.Dir(env.root), "via")
		if err := os.Symlink(filepath.Join(t.TempDir(), "deep"), via); err != nil {
			t.Fatalf("Symlink(%s): %v", via, err)
		}
		sep := string(filepath.Separator)
		climb := strings.Join([]string{
			via, "..", filepath.Base(env.root), filepath.Base(env.versionsRoot()), shrinkWideVersion, toolExtra,
		}, sep)
		planted := map[string]string{
			toolName:    env.versionsRoot() + sep + toolName + sep,
			toolSidecar: env.versionsRoot() + sep + toolSidecar + sep,
			toolExtra:   climb,
			toolAlias:   env.versionDir(shrinkWideVersion) + sep + toolAlias + sep,
		}
		for name, text := range planted {
			link := filepath.Join(linkDir, name)
			if err := os.Remove(link); err != nil {
				t.Fatalf("Remove(%s): %v", link, err)
			}
			if err := os.Symlink(text, link); err != nil {
				t.Fatalf("Symlink(%s): %v", link, err)
			}
		}

		if err := shrinkTo(t, env); err != nil {
			t.Fatalf("Ensure %s: %v", shrinkNarrowVersion, err)
		}
		for _, name := range []string{toolName, toolSidecar, toolExtra} {
			if got, err := os.Readlink(filepath.Join(linkDir, name)); err != nil || got != planted[name] {
				t.Errorf("foreign %s -> %q (%v), want it untouched at %q", name, got, err, planted[name])
			}
		}
		if _, err := os.Lstat(filepath.Join(linkDir, toolAlias)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Lstat(%s) error = %v, want not-exist: a trailing separator still names this tree's %s", toolAlias, err, shrinkWideVersion)
		}
	})

	t.Run("a crash-left staged link of a dropped artifact is retracted", func(t *testing.T) {
		env := newShrinkEnv(t, nil)
		linkDir := filepath.Join(env.root, testLinkDir)
		staged := filepath.Join(linkDir, "."+toolExtra+".newlink")
		if err := os.Symlink(filepath.Join(env.versionDir(shrinkWideVersion), toolExtra), staged); err != nil {
			t.Fatalf("Symlink(%s): %v", staged, err)
		}

		if err := shrinkTo(t, env); err != nil {
			t.Fatalf("Ensure %s: %v", shrinkNarrowVersion, err)
		}
		if _, err := os.Lstat(staged); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Lstat(%s) error = %v, want not-exist: no later publish reuses that temp name", staged, err)
		}
	})

	t.Run("a foreign symlink at a staged-link name is left alone", func(t *testing.T) {
		env := newShrinkEnv(t, nil)
		linkDir := filepath.Join(env.root, testLinkDir)
		staged := filepath.Join(linkDir, "."+toolExtra+".newlink")
		foreign := filepath.Join("/opt", "other", toolExtra)
		if err := os.Symlink(foreign, staged); err != nil {
			t.Fatalf("Symlink(%s): %v", staged, err)
		}

		if err := shrinkTo(t, env); err != nil {
			t.Fatalf("Ensure %s: %v", shrinkNarrowVersion, err)
		}
		if got := readLink(t, staged); got != foreign {
			t.Errorf("foreign %s -> %q, want it untouched at %q", staged, got, foreign)
		}
	})

	t.Run("a link dir resolving out of Root is not swept", func(t *testing.T) {
		env := newShrinkEnv(t, nil)
		linkDir := filepath.Join(env.root, testLinkDir)
		outside := filepath.Join(filepath.Dir(env.root), "outside")
		if err := os.Rename(linkDir, outside); err != nil {
			t.Fatalf("Rename(%s, %s): %v", linkDir, outside, err)
		}
		if err := os.Symlink(outside, linkDir); err != nil {
			t.Fatalf("Symlink the link dir out of Root: %v", err)
		}

		if err := shrinkTo(t, env); err != nil {
			t.Fatalf("Ensure %s: %v", shrinkNarrowVersion, err)
		}
		if got, want := readLink(t, filepath.Join(outside, toolSidecar)), filepath.Join(env.versionDir(shrinkWideVersion), toolSidecar); got != want {
			t.Errorf("%s outside Root -> %q, want it untouched at %q", toolSidecar, got, want)
		}
	})
}

// TestConvenienceLinkPointsAtTheActiveArtifact pins the operator path: the link is
// republished as a symlink at the active version's artifact, so a bare-name lookup
// keeps resolving after the version-addressed move.
func TestConvenienceLinkPointsAtTheActiveArtifact(t *testing.T) {
	env := newFakeEnv(t)
	m := env.manager()

	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	link := filepath.Join(env.root, testLinkDir, toolName)
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("Lstat(%s): %v", link, err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is not a symlink (mode %v)", link, fi.Mode())
	}
	target, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("Readlink: %v", err)
	}
	if target != m.Path() {
		t.Errorf("symlink target = %q, want the active artifact %q", target, m.Path())
	}
	// No temp link may be left behind by the atomic publish.
	if exists(filepath.Join(env.root, testLinkDir, "."+toolName+".newlink")) {
		t.Error("the staged temp link survived publication")
	}
}

// TestEmptyLinkDirPublishesNoLink pins the off switch by ABSENCE: with no LinkDir the
// directory is never created and the install is ready anyway, because the link was
// never an input to anything.
func TestEmptyLinkDirPublishesNoLink(t *testing.T) {
	env := newFakeEnv(t)
	m := env.manager(func(c *Config) { c.LinkDir = "" })

	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if ready, why := m.Ready(); !ready {
		t.Errorf("Ready() = false (%s), want true", why)
	}
	if exists(filepath.Join(env.root, testLinkDir)) {
		t.Error("a link directory was created although LinkDir is empty")
	}
	for _, e := range mustReadDir(t, env.root) {
		if e == toolName {
			t.Error("a bare artifact name was published under Root although LinkDir is empty")
		}
	}
}

// TestConvenienceLinkIsNeverConsultedForReadiness pins the other half: the link is
// CONVENIENCE ONLY. A failed publish, a dangling link, and a link replaced by a plain
// file must all leave readiness and Path untouched, because the manager never reads
// it.
func TestConvenienceLinkIsNeverConsultedForReadiness(t *testing.T) {
	t.Run("a failed publish does not withhold readiness", func(t *testing.T) {
		env := newFakeEnv(t)
		link := filepath.Join(env.root, testLinkDir, toolName)
		env.onRename = failRenameTo(link)
		m := env.manager()

		if err := m.Ensure(t.Context()); err != nil {
			t.Fatalf("Ensure error = %v, want nil: a convenience-link failure must not fail the install", err)
		}
		if ready, why := m.Ready(); !ready {
			t.Errorf("Ready() = false (%s), want true despite the link failure", why)
		}
		if exists(link) {
			t.Error("the link exists although its publish rename failed")
		}
		// And the failed publish leaves no debris in a directory this package does not
		// own: the staged temp is removed on the failure path too, or a co-owner's
		// directory collects one per start.
		if exists(filepath.Join(env.root, testLinkDir, "."+toolName+".newlink")) {
			t.Error("the staged temp link survived the failed publish")
		}
	})

	t.Run("a sabotaged link does not affect a rescan", func(t *testing.T) {
		env := newFakeEnv(t)
		m := env.manager()
		if err := m.Ensure(t.Context()); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		want := m.Path()
		link := filepath.Join(env.root, testLinkDir, toolName)
		if err := os.Remove(link); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		if err := os.Symlink(filepath.Join(env.root, "nowhere"), link); err != nil {
			t.Fatalf("Symlink: %v", err)
		}

		ok, err := m.Rescan(t.Context())
		if !ok || err != nil {
			t.Fatalf("Rescan = (%v, %v), want (true, nil)", ok, err)
		}
		if ready, why := m.Ready(); !ready {
			t.Errorf("Ready() = false (%s), want true: the link is not an integrity input", why)
		}
		if got := m.Path(); got != want {
			t.Errorf("Path() = %q, want the version-directory path %q", got, want)
		}
	})
}

// TestConvenienceLinkSyncFailureWarns pins the last step of the convenience publish.
// The link is already in place by then, so an unsynced parent costs only the link's
// survival across a crash — a warning, never a withheld verdict, and never silence.
func TestConvenienceLinkSyncFailureWarns(t *testing.T) {
	logs := captureLogs(t)
	env := newFakeEnv(t)
	linkDir := filepath.Join(env.root, testLinkDir)
	env.onSync = func(path string) error {
		if path == linkDir {
			return &fs.PathError{Op: "fsync", Path: path, Err: syscall.EIO}
		}
		return nil
	}
	m := env.manager()

	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure error = %v, want nil: the convenience link is never an integrity input", err)
	}
	if ready, why := m.Ready(); !ready {
		t.Errorf("Ready() = false (%s), want true", why)
	}
	got := logs.at(slog.LevelWarn, "reason")
	if len(got) != 1 || got[0].attrs["reason"] != syscall.EIO.Error() || got[0].attrs["path"] != testLinkDir {
		t.Errorf("Warn records carrying a reason = %v, want 1 for the unsynced link directory naming %s and %q",
			got, testLinkDir, syscall.EIO.Error())
	}
	// The injected error names the directory, as a real fsync failure does.
	if leaked := logs.mentioning(env.root); len(leaked) != 0 {
		t.Errorf("records naming the server path %s = %v, want none", env.root, leaked)
	}
}

func mustReadDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// TestConvenienceLinkPublishStaysUnderRoot pins the link publish inside Root.
// LinkDir is a sibling of the installation root, so the custody walk never judges
// it, and the README says it is commonly co-owned: a symlink planted at its name is
// a shape to expect. An unconfined publish follows it and writes outside Root,
// which the package says is the only tree it writes.
func TestConvenienceLinkPublishStaysUnderRoot(t *testing.T) {
	env := newFakeEnv(t)
	outside := filepath.Join(filepath.Dir(env.root), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("MkdirAll the directory outside Root: %v", err)
	}
	if err := os.MkdirAll(env.root, 0o755); err != nil {
		t.Fatalf("MkdirAll Root: %v", err)
	}
	// Another owner of the tree puts a pointer out of Root at the link directory's
	// name, which sticky permits: it restricts removal and renaming, never CREATE.
	if err := os.Symlink(outside, filepath.Join(env.root, testLinkDir)); err != nil {
		t.Fatalf("Symlink the link dir out of Root: %v", err)
	}

	m := env.manager()
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	if entries := mustReadDir(t, outside); len(entries) != 0 {
		t.Errorf("the publish wrote %v outside Root, want nothing", entries)
	}
	// And the failure is a warning, not a withheld verdict: the link is not an
	// integrity input, so an unpublishable one must not cost readiness.
	if ready, why := m.Ready(); !ready {
		t.Errorf("Ready() = false (%s), want true: the convenience link is never an integrity input", why)
	}
	if got, want := m.Path(), filepath.Join(env.versionDir(pinnedVersion), toolName); got != want {
		t.Errorf("Path() = %q, want %q", got, want)
	}
}

// TestTheStateRecordStaysInTheJudgedVersionsDirectory pins where the record
// lives. Root reaches the custody check only as an ancestor, so a sticky Root
// passes while letting another principal create entries in it, the record's
// former name included. The record and its temp sweep live in the versions
// directory, which the check judges itself, and neither the name the record had
// at Root before nor a stale temp at Root is written, followed or removed.
func TestTheStateRecordStaysInTheJudgedVersionsDirectory(t *testing.T) {
	env := newFakeEnv(t)
	outside := filepath.Join(filepath.Dir(env.root), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("MkdirAll the directory outside Root: %v", err)
	}
	if err := os.Chmod(env.root, os.ModeSticky|0o777); err != nil {
		t.Fatalf("chmod Root sticky and shared: %v", err)
	}
	victim := filepath.Join(outside, "victim")
	const want = "ORIGINAL\n"
	if err := os.WriteFile(victim, []byte(want), 0o600); err != nil {
		t.Fatalf("seed the file outside Root: %v", err)
	}
	former := filepath.Join(env.root, toolName+"-state.json")
	symlinkAt(t, victim, former)
	staleAtRoot := filepath.Join(env.root, filesafe.TempName())
	if err := os.WriteFile(staleAtRoot, []byte("x"), fileMode); err != nil {
		t.Fatalf("plant a stale temp at Root: %v", err)
	}
	old := time.Now().Add(-2 * staleTempAge)
	if err := os.Chtimes(staleAtRoot, old, old); err != nil {
		t.Fatalf("age the stale temp: %v", err)
	}

	if err := env.manager().Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	if got, err := os.ReadFile(victim); err != nil || string(got) != want {
		t.Errorf("the file outside Root = %q, %v, want it untouched at %q", got, err, want)
	}
	if got := readLink(t, former); got != victim {
		t.Errorf("%s -> %q, want the entry at the former name untouched", former, got)
	}
	if !exists(staleAtRoot) {
		t.Errorf("a temp at Root was swept, want Root's entries left alone")
	}
	blob, err := os.ReadFile(env.statePath())
	if err != nil {
		t.Fatalf("the state record in the versions directory: %v", err)
	}
	var rec stateRecord
	if err := json.Unmarshal(blob, &rec); err != nil || rec.ActiveVersion != pinnedVersion {
		t.Errorf("state record = %+v, %v, want the active version %s", rec, err, pinnedVersion)
	}
}

// readLink returns the text of the symlink at path, failing the test when path is
// anything else.
func readLink(t *testing.T, path string) string {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat(%s): %v", path, err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is not a symlink (mode %v)", path, fi.Mode())
	}
	text, err := os.Readlink(path)
	if err != nil {
		t.Fatalf("Readlink(%s): %v", path, err)
	}
	return text
}

// TestConvenienceLinksPublishOnlyThePrimary pins the link set: one link, for the
// primary, into the active version directory, with no staged temp link left. The
// archive's sidecar gets none, because pin never installs it.
func TestConvenienceLinksPublishOnlyThePrimary(t *testing.T) {
	env := newFakeEnv(t)
	if err := env.manager().Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	linkDir := filepath.Join(env.root, testLinkDir)
	if got, want := dirNames(t, linkDir), []string{toolName}; !slices.Equal(got, want) {
		t.Errorf("the link dir holds %v, want %v", got, want)
	}
	if got, want := readLink(t, filepath.Join(linkDir, toolName)), filepath.Join(env.versionDir(pinnedVersion), toolName); got != want {
		t.Errorf("%s -> %q, want %q", toolName, got, want)
	}
}

// TestConvenienceLinksFollowAVersionSwitch pins that the primary's link moves to
// the newly activated version rather than staying on the old one, where it would
// dangle once retention prunes it.
func TestConvenienceLinksFollowAVersionSwitch(t *testing.T) {
	const nextVersion = "2.14.3"
	env := newFakeEnv(t)
	if err := env.manager().Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure %s: %v", pinnedVersion, err)
	}
	env.placeVersion(nextVersion)

	m := env.manager(func(c *Config) { c.Version = nextVersion })
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure %s: %v", nextVersion, err)
	}
	if got := m.Version(); got != nextVersion {
		t.Fatalf("active version = %q, want %q", got, nextVersion)
	}
	if got, want := readLink(t, filepath.Join(env.root, testLinkDir, toolName)), filepath.Join(env.versionDir(nextVersion), toolName); got != want {
		t.Errorf("%s -> %q, want %q", toolName, got, want)
	}
}

// TestConvenienceLinksRetractADanglingOwnedLink pins that ownership is read from the
// link text and never from its target: a link of this manager's shape into a version
// directory retention already pruned is still its own, so it is removed.
func TestConvenienceLinksRetractADanglingOwnedLink(t *testing.T) {
	env := newFakeEnv(t)
	linkDir := filepath.Join(env.root, testLinkDir)
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	pruned := filepath.Join(env.versionDir("2.0.0"), toolExtra)
	if exists(pruned) {
		t.Fatalf("%s exists, so the planted link would not dangle", pruned)
	}
	link := filepath.Join(linkDir, toolExtra)
	if err := os.Symlink(pruned, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	if err := env.manager().Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if _, err := os.Lstat(link); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Lstat(%s) error = %v, want not-exist: a dangling link of this manager's shape must be retracted", toolExtra, err)
	}
}

// TestConvenienceLinksLeaveAForeignEntryAlone pins the ownership rule in the
// co-owned link directory, through the publish and a rescan. Another
// installer's entry at the primary's name is not replaced, one at another name is
// not retracted, and neither stops the rest: only an empty slot or a link of this
// manager's own shape is ever touched.
func TestConvenienceLinksLeaveAForeignEntryAlone(t *testing.T) {
	other := map[string]string{toolName: toolSidecar, toolExtra: toolName}
	foreign := map[string]func(env *fakeEnv, at string) string{
		"a link into another tool tree": func(env *fakeEnv, at string) string {
			return filepath.Join(env.root, "opt", at, "1.0.0", at)
		},
		"a link into this tree at another artifact": func(env *fakeEnv, at string) string {
			return filepath.Join(env.versionDir(pinnedVersion), other[at])
		},
		"a relative link": func(_ *fakeEnv, at string) string {
			return filepath.Join("..", toolName+versionsSuffix, pinnedVersion, at)
		},
	}
	for name, targetOf := range foreign {
		for _, at := range []string{toolName, toolExtra} {
			t.Run(fmt.Sprintf("%s, at %s", name, at), func(t *testing.T) {
				env := newFakeEnv(t)
				linkDir := filepath.Join(env.root, testLinkDir)
				if err := os.MkdirAll(linkDir, 0o755); err != nil {
					t.Fatalf("MkdirAll: %v", err)
				}
				planted := map[string]string{
					at:          targetOf(env, at),
					"othertool": filepath.Join(env.root, "opt", "othertool", "2.0.0", "othertool"),
				}
				for link, target := range planted {
					if err := os.Symlink(target, filepath.Join(linkDir, link)); err != nil {
						t.Fatalf("Symlink(%s): %v", link, err)
					}
				}
				m := env.manager()

				if err := m.Ensure(t.Context()); err != nil {
					t.Fatalf("Ensure: %v", err)
				}
				if _, err := m.Rescan(t.Context()); err != nil {
					t.Fatalf("Rescan: %v", err)
				}
				for link, want := range planted {
					if got := readLink(t, filepath.Join(linkDir, link)); got != want {
						t.Errorf("foreign %s -> %q, want it untouched at %q", link, got, want)
					}
				}
				if at == toolName {
					return
				}
				if got, want := readLink(t, filepath.Join(linkDir, toolName)), filepath.Join(env.versionDir(pinnedVersion), toolName); got != want {
					t.Errorf("%s -> %q, want %q: a foreign entry must not stop the primary's link", toolName, got, want)
				}
			})
		}
	}
}
