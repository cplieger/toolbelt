package pin

import (
	"context"
	"errors"
	"fmt"
	"io"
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

// failIn makes one of m's reads of the version directory dir fail with errno:
// at "open" its open, at "read" the sentinel read, and at any other name that
// entry's Lstat through the handle, "." being the directory's own.
func failIn(m *Manager, dir, at string, errno syscall.Errno) {
	fail := func(name string) error { return &fs.PathError{Op: "open", Path: name, Err: errno} }
	switch at {
	case "open":
		m.openVersion = func(path string) (*os.Root, error) {
			if path == dir {
				return nil, fail(path)
			}
			return os.OpenRoot(path)
		}
	case "read":
		m.readSentinel = func(root *os.Root) ([]byte, error) {
			if root.Name() == dir {
				return nil, fail(sentinelName)
			}
			return readSentinel(root)
		}
	default:
		m.lstatIn = func(root *os.Root, name string) (fs.FileInfo, error) {
			if root.Name() == dir && name == at {
				return nil, fail(name)
			}
			return root.Lstat(name)
		}
	}
}

// TestAVersionDirectoryItCouldNotReadIsNeverReadAsIncomplete pins the
// could-not-look rule at its most destructive sites. A read about the pin's
// directory that fails says nothing about it, an ENOENT from a read the
// sentinel's own Lstat found present included: the partial sweep keeps it,
// selection neither activates nor reinstalls it, the verified predecessor
// serves, and Ensure answers with the reason, which names no path. Rescan then
// serves the predecessor and its prune spares the pin.
func TestAVersionDirectoryItCouldNotReadIsNeverReadAsIncomplete(t *testing.T) {
	type fault struct {
		at    string
		errno syscall.Errno
	}
	faults := map[string]fault{
		"it cannot be opened":                      {"open", syscall.EIO},
		"it cannot be examined":                    {".", syscall.EIO},
		"its sentinel cannot be examined":          {sentinelName, syscall.EIO},
		"its sentinel read fails":                  {"read", syscall.EIO},
		"its present sentinel's read meets ENOENT": {"read", syscall.ENOENT},
		"its installed binary cannot be examined":  {toolName, syscall.EIO},
	}
	for name, f := range faults {
		t.Run(name, func(t *testing.T) {
			env := newFakeEnv(t)
			pinDir := env.placeVersion(pinnedVersion)
			env.placeVersion(prevVersion)
			m := env.manager()
			failIn(m, pinDir, f.at, f.errno)

			err := m.Ensure(t.Context())
			if !errors.Is(err, f.errno) || !strings.Contains(err.Error(), "could not be inspected") || strings.Contains(err.Error(), env.root) {
				t.Fatalf("Ensure error = %v, want the pin's inspection failure, matching %v and naming no path", err, f.errno)
			}
			if !exists(pinDir) {
				t.Fatalf("Ensure deleted %s, which it could not inspect", pinDir)
			}
			if env.fetchCount() != 0 {
				t.Errorf("fetches = %d, want 0: an install replaces the pin's directory, which it could not inspect", env.fetchCount())
			}
			if got := m.Version(); got != prevVersion {
				t.Errorf("Version() = %q, want the predecessor %q serving", got, prevVersion)
			}
			if ok, err := m.Rescan(t.Context()); !ok || err != nil {
				t.Fatalf("Rescan = (%v, %v), want (true, nil) with the predecessor serving", ok, err)
			}
			if !exists(pinDir) {
				t.Errorf("Rescan deleted %s, which it could not inspect", pinDir)
			}
		})
	}
}

// TestAnUnlistableInstallationRootIsNotAnEmptyOne pins the inventory's listing:
// a versions directory the custody check made and judged that then cannot be
// listed, or is gone at the listing, is not an empty one. Ensure installs
// nothing over what it could not see, Rescan answers the listing's reason
// rather than ErrNoVersion, and neither deletes anything.
func TestAnUnlistableInstallationRootIsNotAnEmptyOne(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EIO, syscall.ENOENT} {
		for _, op := range []string{"Ensure", "Rescan"} {
			t.Run(op+" "+errno.Error(), func(t *testing.T) {
				env := newFakeEnv(t)
				pinDir := env.placeVersion(pinnedVersion)
				m := env.manager()
				m.readDir = func(path string) ([]fs.DirEntry, error) {
					if path == env.versionsRoot() {
						return nil, &fs.PathError{Op: "readdirent", Path: path, Err: errno}
					}
					return os.ReadDir(path)
				}
				var err error
				if op == "Ensure" {
					err = m.Ensure(t.Context())
				} else {
					_, err = m.Rescan(t.Context())
				}
				if !errors.Is(err, errno) || errors.Is(err, ErrNoVersion) || strings.Contains(err.Error(), env.root) {
					t.Errorf("%s error = %v, want the listing's %v naming no path, never ErrNoVersion", op, err, errno)
				}
				if env.fetchCount() != 0 {
					t.Errorf("fetches = %d, want 0: nothing is installed over a root that could not be listed", env.fetchCount())
				}
				if !exists(pinDir) {
					t.Errorf("%s deleted %s", op, pinDir)
				}
				if ready, _ := m.Ready(); ready {
					t.Errorf("Ready() = true after a listing that failed")
				}
			})
		}
	}
}

// TestAPinItCouldNotInspectIsNeverPruned pins the retention filter. The pin's
// probe cannot start, so selection learns nothing about it and serves the newest
// predecessor. Retention keeps one fallback and, past it, prunes every older
// directory without asking its role: the pin, activated before both, would go on
// the fresh scan's word that it is complete, unless what selection could not
// inspect is left out.
func TestAPinItCouldNotInspectIsNeverPruned(t *testing.T) {
	env := newFakeEnv(t)
	pinDir := env.placeVersion(pinnedVersion)
	env.placeVersion("1.0.0")
	env.placeVersion(prevVersion)
	for version, at := range map[string]time.Time{
		pinnedVersion: placedAt,
		"1.0.0":       placedAt.Add(time.Hour),
		prevVersion:   placedAt.Add(2 * time.Hour),
	} {
		if err := os.Chtimes(env.versionDir(version), at, at); err != nil {
			t.Fatalf("Chtimes(%s): %v", version, err)
		}
	}
	pinBin := filepath.Join(pinDir, toolName)
	env.onProbe = func(bin string) ([]byte, error) {
		if bin == pinBin {
			// What exec returns when the system refuses to start a program.
			return nil, &startError{err: &fs.PathError{Op: "fork/exec", Path: bin, Err: syscall.EMFILE}}
		}
		return env.probeAnswer(bin)
	}
	m := env.manager()

	if ok, err := m.Rescan(t.Context()); !ok || err != nil {
		t.Fatalf("Rescan = (%v, %v), want (true, nil) with the newest predecessor serving", ok, err)
	}
	if got := m.Version(); got != prevVersion {
		t.Errorf("Version() = %q, want %q", got, prevVersion)
	}
	if dirs := env.versionDirs(); !slices.Equal(dirs, []string{"1.0.0", prevVersion, pinnedVersion}) {
		t.Errorf("version directories after the prune = %v, want the pin, the active version and one fallback", dirs)
	}

	err := m.Ensure(t.Context())
	if !errors.Is(err, syscall.EMFILE) || !strings.Contains(err.Error(), "could not be inspected") || strings.Contains(err.Error(), env.root) {
		t.Fatalf("Ensure error = %v, want the pin's inspection failure, matching EMFILE and naming no path", err)
	}
	if env.fetchCount() != 0 {
		t.Errorf("fetches = %d, want 0: an install replaces the pin's directory, which could not be inspected", env.fetchCount())
	}
	if !exists(pinDir) {
		t.Errorf("Ensure deleted %s, which it could not inspect", pinDir)
	}
}

// TestProbeUnstartedIsOnlyAFailureToStart pins which probe failures say nothing
// about the artifact: a command that never started, whatever stopped it, a
// deadline included. ENOEXEC is the kernel's verdict on the file itself, and an
// artifact that ran and failed answered, an errno it failed with included.
func TestProbeUnstartedIsOnlyAFailureToStart(t *testing.T) {
	for err, want := range map[error]bool{
		&startError{err: syscall.EMFILE}:                            true,
		&startError{err: context.DeadlineExceeded}:                  true,
		fmt.Errorf("probing: %w", &startError{err: syscall.EACCES}): true,
		&startError{err: syscall.ENOEXEC}:                           false,
		syscall.EIO:                                                 false,
		errors.New("exit status 1"):                                 false,
		errors.New("signal: killed"):                                false,
	} {
		if got := probeUnstarted(err); got != want {
			t.Errorf("probeUnstarted(%v) = %v, want %v", err, got, want)
		}
	}
	if probeUnstarted(nil) {
		t.Error("probeUnstarted(nil) = true")
	}
}

// TestARecordedRefusalWithdrawsTheActiveVersionAtOnce pins the refusal's
// visibility: the operation that records it withdraws the active version in the
// same lock acquisition, so a reader during the rest of the operation is never
// handed an artifact from the refused tree.
func TestARecordedRefusalWithdrawsTheActiveVersionAtOnce(t *testing.T) {
	env := newFakeEnv(t)
	m := env.manager()
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if m.Path() == "" {
		t.Fatal("no version is active after a clean Ensure")
	}
	m.setCustody(errors.New("the installation root is writable by group 1000"))
	if got := m.Path(); got != "" {
		t.Errorf("Path() = %q right after a refusal was recorded, want none", got)
	}
	if ready, _ := m.Ready(); ready {
		t.Error("Ready() = true right after a refusal was recorded")
	}
}

// TestAStagedArtifactThatCannotBeExaminedFailsWithItsReason pins the staged
// move's could-not-look leg: an install whose extracted artifact cannot be
// examined fails saying so, with the system's reason and no server path, never
// "no self-contained executable", and publishes nothing. An archive whose
// ArtifactDir is a regular file makes the look fail with ENOTDIR.
func TestAStagedArtifactThatCannotBeExaminedFailsWithItsReason(t *testing.T) {
	env := newFakeEnv(t)
	env.useArchive(buildZip(t, map[string]zipEntry{env.release.ArtifactDir: {body: "not a directory\n", mode: 0o644}}))
	m := env.manager()
	err := m.Ensure(t.Context())
	if !errors.Is(err, syscall.ENOTDIR) || !strings.Contains(err.Error(), "is not reachable inside the staging tree") || strings.Contains(err.Error(), env.root) {
		t.Fatalf("Ensure error = %v, want the staged artifact's ENOTDIR, naming no server path", err)
	}
	if dirs := env.versionDirs(); len(dirs) != 0 {
		t.Errorf("published %v from a staged artifact that could not be examined", dirs)
	}
}

// TestAnUnexaminableLinkDirRetractsNoFormerLink pins the alias guard's
// could-not-look leg: when the link dir cannot be examined, a former link dir
// cannot be told apart from it, so its links stay, this manager's own included,
// and a warning says why. A link dir under a regular file fails with ENOTDIR.
func TestAnUnexaminableLinkDirRetractsNoFormerLink(t *testing.T) {
	logs := captureLogs(t)
	var owned string
	env, _ := newFormerEnv(t, func(env *fakeEnv, dir string) {
		owned = filepath.Join(dir, toolName)
		symlinkAt(t, filepath.Join(env.versionDir(prevVersion), toolName), owned)
	})
	if err := os.WriteFile(filepath.Join(env.root, "file"), nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	m := env.manager(withFormer, func(c *Config) { c.LinkDir = "file/bin" })
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if _, err := os.Lstat(owned); err != nil {
		t.Errorf("the owned former link was retracted although the link dir could not be examined: %v", err)
	}
	warned := slices.ContainsFunc(logs.messages(slog.LevelWarn), func(msg string) bool {
		return strings.HasPrefix(msg, "not retracting the convenience symlinks in the former link dirs")
	})
	if !warned {
		t.Errorf("warnings = %q, want one saying the former link dirs are not retracted", logs.messages(slog.LevelWarn))
	}
}

// TestALinkDirItCannotCreateLeavesNoFormerLink pins the alias guard's other
// leg: a LinkDir that is absent once its creation was refused cannot be what a
// former link dir resolves to, so the former links go, each former dir judged on
// its own, and a refused former dir keeps its link. A LinkDir that exists and is
// refused keeps them all, since a former link dir may be it under another name.
// A shared parent refuses the creation.
func TestALinkDirItCannotCreateLeavesNoFormerLink(t *testing.T) {
	for name, retracted := range map[string]bool{"absent": true, "refused": false} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			var owned string
			env, _ := newFormerEnv(t, func(env *fakeEnv, dir string) {
				owned = filepath.Join(dir, toolName)
				symlinkAt(t, filepath.Join(env.versionDir(prevVersion), toolName), owned)
			})
			refusedFormer := filepath.Join(env.root, "shared-old")
			if err := os.Mkdir(refusedFormer, 0o755); err != nil {
				t.Fatalf("Mkdir: %v", err)
			}
			kept := filepath.Join(refusedFormer, toolName)
			symlinkAt(t, filepath.Join(env.versionDir(prevVersion), toolName), kept)
			shared := filepath.Join(env.root, "shared")
			if err := os.Mkdir(shared, 0o755); err != nil {
				t.Fatalf("Mkdir: %v", err)
			}
			if !retracted {
				if err := os.Mkdir(filepath.Join(shared, "bin"), 0o755); err != nil {
					t.Fatalf("Mkdir: %v", err)
				}
			}
			for _, dir := range []string{shared, refusedFormer} {
				if err := os.Chmod(dir, 0o777); err != nil {
					t.Fatalf("Chmod: %v", err)
				}
			}
			m := env.manager(func(c *Config) {
				c.LinkDir = "shared/bin"
				c.FormerLinkDirs = []string{formerLinkDir, "shared-old"}
			})
			if err := m.Ensure(t.Context()); err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			_, err := os.Lstat(owned)
			if gone := errors.Is(err, fs.ErrNotExist); gone != retracted || (!retracted && err != nil) {
				t.Errorf("Lstat(the owned former link) = %v, want it retracted = %v", err, retracted)
			}
			if _, err := os.Lstat(kept); err != nil {
				t.Errorf("Lstat(the link in the refused former dir) = %v, want it kept", err)
			}
			if _, err := os.Lstat(filepath.Join(shared, "bin", toolName)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("Lstat(the link under a refused parent) = %v, want nothing published", err)
			}
			warned := slices.ContainsFunc(logs.messages(slog.LevelWarn), func(msg string) bool {
				return strings.HasPrefix(msg, "not retracting the convenience symlinks in the former link dirs")
			})
			if warned == retracted {
				t.Errorf("warnings = %q, want the former links' warning only when they are kept", logs.messages(slog.LevelWarn))
			}
		})
	}
}

// TestAForeignEntryAtTheStagingNameIsLeftAlone pins the staging slot's ownership
// rule. publishLink stages its link under a dot name beside the primary's, in a
// directory other installers share: an entry there that is not this manager's
// own link is not removed, and nothing is published over it.
func TestAForeignEntryAtTheStagingNameIsLeftAlone(t *testing.T) {
	logs := captureLogs(t)
	env := newFakeEnv(t)
	linkDir := filepath.Join(env.root, testLinkDir)
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	foreign := filepath.Join(linkDir, stagedLinkName(toolName))
	if err := os.WriteFile(foreign, []byte("not ours"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := env.manager().Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if raw, err := os.ReadFile(foreign); err != nil || string(raw) != "not ours" {
		t.Errorf("the foreign entry at the staging name = %q, %v, want it untouched", raw, err)
	}
	if _, err := os.Lstat(filepath.Join(linkDir, toolName)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Lstat(primary link) = %v, want nothing published over a foreign staging entry", err)
	}
	if !warnedAbout(logs, filepath.Join(testLinkDir, stagedLinkName(toolName))) {
		t.Errorf("no warning names the staging entry, want one")
	}
}

// TestAPinPublishedButNotInspectableIsNoSuccess pins Ensure's answer after an
// install whose published directory then cannot be inspected, a read that fails
// or a directory gone at its open: the selection that follows serves the
// predecessor, and Ensure returns that failure rather than success on an older
// version.
func TestAPinPublishedButNotInspectableIsNoSuccess(t *testing.T) {
	for name, want := range map[string]error{"its sentinel read fails": syscall.EIO, "it is gone at its open": syscall.ENOENT} {
		t.Run(name, func(t *testing.T) {
			env := newFakeEnv(t)
			env.placeVersion(prevVersion)
			m := env.manager()
			pinDir := env.versionDir(pinnedVersion)
			m.readSentinel = func(dir *os.Root) ([]byte, error) {
				if dir.Name() == pinDir && env.fetchCount() > 0 && want == syscall.EIO {
					return nil, &fs.PathError{Op: "open", Path: sentinelName, Err: syscall.EIO}
				}
				return readSentinel(dir)
			}
			m.openVersion = func(path string) (*os.Root, error) {
				if path == pinDir && env.fetchCount() > 0 && want == syscall.ENOENT {
					return openWhileAway(t, path)
				}
				return os.OpenRoot(path)
			}
			err := m.Ensure(t.Context())
			if !errors.Is(err, want) || !strings.Contains(err.Error(), "could not be inspected") {
				t.Fatalf("Ensure error = %v, want the published pin's inspection failure, matching %v", err, want)
			}
			if env.fetchCount() != 1 {
				t.Errorf("fetches = %d, want the one install", env.fetchCount())
			}
			if got := m.Version(); got != prevVersion {
				t.Errorf("Version() = %q, want the predecessor %q serving", got, prevVersion)
			}
			if !exists(pinDir) {
				t.Errorf("the published pin was deleted")
			}
		})
	}
}

// TestAPinGoneBeforeTheSelectionAfterItsInstallIsNoSuccess pins that an install
// succeeds only when the pin it published serves: a pin gone by the listing
// that follows the install leaves the predecessor serving, and Ensure says the
// pin was not selected.
func TestAPinGoneBeforeTheSelectionAfterItsInstallIsNoSuccess(t *testing.T) {
	env := newFakeEnv(t)
	env.placeVersion(prevVersion)
	m := env.manager()
	pinDir := env.versionDir(pinnedVersion)
	m.readDir = func(path string) ([]fs.DirEntry, error) {
		if path == env.versionsRoot() && env.fetchCount() > 0 && exists(pinDir) {
			if err := os.Rename(pinDir, filepath.Join(env.root, "away")); err != nil {
				t.Fatalf("Rename: %v", err)
			}
		}
		return os.ReadDir(path)
	}
	err := m.Ensure(t.Context())
	if err == nil || err.Error() != "the pinned version "+pinnedVersion+" was installed, but selection did not activate it" {
		t.Fatalf("Ensure error = %v, want the pin not selected", err)
	}
	if ready, why := m.Ready(); !ready || m.Version() != prevVersion {
		t.Errorf("Ready() = (%v, %v), Version() = %q, want the predecessor %q serving", ready, why, m.Version(), prevVersion)
	}
}

// TestAListingThatFailsAfterTheInstallIsTheAnswer pins the selection after an
// install when its listing fails: Ensure answers that failure, the published
// pin is kept, and nothing serves on a scan that could not see the tree.
func TestAListingThatFailsAfterTheInstallIsTheAnswer(t *testing.T) {
	env := newFakeEnv(t)
	env.placeVersion(prevVersion)
	m := env.manager()
	sentinel := filepath.Join(env.versionDir(pinnedVersion), sentinelName)
	m.readDir = func(path string) ([]fs.DirEntry, error) {
		if path == env.versionsRoot() && exists(sentinel) {
			return nil, &fs.PathError{Op: "readdirent", Path: path, Err: syscall.EIO}
		}
		return os.ReadDir(path)
	}
	err := m.Ensure(t.Context())
	if !errors.Is(err, syscall.EIO) || strings.Contains(err.Error(), env.root) {
		t.Fatalf("Ensure error = %v, want the listing's EIO naming no path", err)
	}
	if !exists(sentinel) {
		t.Errorf("the published pin was removed")
	}
	if ready, _ := m.Ready(); ready {
		t.Errorf("Ready() = true after a selection whose listing failed")
	}
}

// TestAListingThatFailsAfterTheDownloadInstallsNothing pins the second pass's
// own selection: when its listing fails, the download is not installed over
// a tree it could not see, Ensure answers that failure, and nothing serves.
func TestAListingThatFailsAfterTheDownloadInstallsNothing(t *testing.T) {
	env := newFakeEnv(t)
	env.placeVersion(prevVersion)
	m := env.manager()
	m.readDir = func(path string) ([]fs.DirEntry, error) {
		if path == env.versionsRoot() && env.fetchCount() > 0 {
			return nil, &fs.PathError{Op: "readdirent", Path: path, Err: syscall.EIO}
		}
		return os.ReadDir(path)
	}
	err := m.Ensure(t.Context())
	if !errors.Is(err, syscall.EIO) || strings.Contains(err.Error(), env.root) {
		t.Fatalf("Ensure error = %v, want the listing's EIO naming no path", err)
	}
	if env.fetchCount() != 1 || exists(env.versionDir(pinnedVersion)) {
		t.Errorf("fetches = %d, pin directory present = %v, want one download installed nowhere",
			env.fetchCount(), exists(env.versionDir(pinnedVersion)))
	}
	if ready, _ := m.Ready(); ready {
		t.Errorf("Ready() = true after a selection whose listing failed")
	}
}

// openWhileAway opens path while its directory is renamed away, which fails with
// ENOENT, and moves the directory back before returning: a directory gone at the
// open and restored right after it.
func openWhileAway(t *testing.T, path string) (*os.Root, error) {
	t.Helper()
	away := path + ".away"
	if err := os.Rename(path, away); err != nil {
		t.Fatalf("Rename away: %v", err)
	}
	root, err := os.OpenRoot(path)
	if err := os.Rename(away, path); err != nil {
		t.Fatalf("Rename back: %v", err)
	}
	return root, err
}

// TestAFirstSelectionsInspectionFailureOutlastsTheInstall pins that an
// inspection failure the operation met before its install still keeps that
// directory from retention after it, even when the scan after the install reads
// it: one successful read says nothing about the failure.
func TestAFirstSelectionsInspectionFailureOutlastsTheInstall(t *testing.T) {
	env := newFakeEnv(t)
	env.placeVersion(prevVersion)
	older := env.placeVersion("1.0.0")
	m := env.manager()
	m.readSentinel = func(dir *os.Root) ([]byte, error) {
		if dir.Name() == older && env.fetchCount() == 0 {
			return nil, &fs.PathError{Op: "open", Path: sentinelName, Err: syscall.EIO}
		}
		return readSentinel(dir)
	}
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got := m.Version(); got != pinnedVersion {
		t.Fatalf("Version() = %q, want the installed pin", got)
	}
	if !exists(older) {
		t.Errorf("retention deleted %s, whose sentinel the same operation could not read", older)
	}
}

// TestAWidePinIsReinstalled pins the replacement a refusal on evidence still
// earns: a pinned directory with an entry others can write is excluded,
// reinstalled from the verified archive, and the fresh copy serves.
func TestAWidePinIsReinstalled(t *testing.T) {
	env := newFakeEnv(t)
	dir := env.placeVersion(pinnedVersion)
	bin := filepath.Join(dir, toolName)
	if err := os.Chmod(bin, 0o777); err != nil {
		t.Fatalf("chmod the artifact: %v", err)
	}
	m := env.manager()
	probesBefore := -1
	env.onRename = func(_, newpath string) error {
		if newpath == dir {
			probesBefore = env.countCalls("probe " + bin)
		}
		return nil
	}
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if env.fetchCount() != 1 {
		t.Errorf("fetches = %d, want 1: a wide pin is reinstalled", env.fetchCount())
	}
	if probesBefore != 0 {
		t.Errorf("the refused copy was probed %d times before the fresh copy replaced it, want none", probesBefore)
	}
	if ready, why := m.Ready(); !ready || m.Version() != pinnedVersion {
		t.Errorf("Ready() = (%v, %v), Version() = %q, want the reinstalled pin ready", ready, why, m.Version())
	}
	fi, err := os.Stat(bin)
	if err != nil || fi.Mode().Perm()&0o022 != 0 {
		t.Errorf("Stat(%s) = %v, %v, want the fresh copy writable by its owner alone", bin, fi, err)
	}
	if got := env.countCalls("probe " + bin); got == 0 {
		t.Errorf("the reinstalled pin was never probed")
	}
}

// onWarn is a log handler that calls on for each Warn record.
type onWarn struct{ on func(slog.Record) }

func (onWarn) Enabled(context.Context, slog.Level) bool { return true }

func (h onWarn) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelWarn {
		h.on(r)
	}
	return nil
}

func (h onWarn) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h onWarn) WithGroup(string) slog.Handler { return h }

// TestARefusalIsRecordedBeforeItIsLogged pins the order in checkCustody: the
// refusal withdraws the active version before the log line about it is written,
// so a log handler that blocks never holds a refused tree's version in a
// reader's hands.
func TestARefusalIsRecordedBeforeItIsLogged(t *testing.T) {
	env := newFakeEnv(t)
	var m *Manager
	var seen []string
	h := onWarn{on: func(r slog.Record) {
		if strings.HasPrefix(r.Message, "this process does not exclusively control the installation tree") {
			ready, _ := m.Ready()
			seen = append(seen, fmt.Sprintf("ready=%v path=%q version=%q entry=%q", ready, m.Path(), m.Version(), m.PathEntry()))
		}
	}}
	m = env.manager(func(c *Config) { c.Logger = slog.New(h) })
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if err := os.Chmod(env.root, 0o777); err != nil {
		t.Fatalf("chmod the install root: %v", err)
	}
	if _, err := m.Rescan(t.Context()); !refusedForCustody(err) {
		t.Fatalf("Rescan error = %v, want the custody refusal", err)
	}
	want := `ready=false path="" version="" entry=""`
	if len(seen) != 1 || seen[0] != want {
		t.Errorf("readers at the refusal's log line saw %q, want one %q", seen, want)
	}
}

// TestAReadThatFailsOnceIsTheAnswer pins that the partial sweep and the
// selection read one scan: a sentinel read that fails once keeps the pin out of
// both, and its failure is Ensure's answer, never lost to a second read that
// happens to succeed.
func TestAReadThatFailsOnceIsTheAnswer(t *testing.T) {
	env := newFakeEnv(t)
	pinDir := env.placeVersion(pinnedVersion)
	env.placeVersion(prevVersion)
	m := env.manager()
	failed := false
	m.readSentinel = func(dir *os.Root) ([]byte, error) {
		if dir.Name() == pinDir && !failed {
			failed = true
			return nil, &fs.PathError{Op: "open", Path: sentinelName, Err: syscall.EIO}
		}
		return readSentinel(dir)
	}
	if err := m.Ensure(t.Context()); !errors.Is(err, syscall.EIO) {
		t.Fatalf("Ensure error = %v, want the one failed read's EIO", err)
	}
	if env.fetchCount() != 0 || !exists(pinDir) {
		t.Errorf("fetches = %d, pin kept = %v, want no install and the pin kept", env.fetchCount(), exists(pinDir))
	}
	if got := m.Version(); got != prevVersion {
		t.Errorf("Version() = %q, want the predecessor %q serving", got, prevVersion)
	}
}

// TestAVersionDirectoryReplacedWhileReadIsKept pins the scan's answer for an
// incomplete version directory that is gone or replaced while it is read: at
// its open, at its sentinel or at its primary. An operator removes the
// interrupted copy and restores a complete one at that moment. What the scan read
// is no partial install of what the name now holds, so the restored copy is
// neither swept nor probed, and the pin installs beside it.
func TestAVersionDirectoryReplacedWhileReadIsKept(t *testing.T) {
	for _, at := range []string{"open", sentinelName, toolName} {
		t.Run(at, func(t *testing.T) {
			env := newFakeEnv(t)
			prev := env.placeVersion(prevVersion)
			if err := os.Remove(filepath.Join(prev, toolName)); err != nil {
				t.Fatalf("Remove: %v", err)
			}
			m := env.manager()
			restored := false
			restore := func(dir string) bool {
				if dir != prev || restored {
					return false
				}
				restored = true
				if err := os.RemoveAll(prev); err != nil {
					t.Fatalf("RemoveAll: %v", err)
				}
				env.placeVersion(prevVersion)
				return true
			}
			switch at {
			case "open":
				m.openVersion = func(path string) (*os.Root, error) {
					if path != prev || restored {
						return os.OpenRoot(path)
					}
					root, err := openWhileAway(t, path)
					restore(path)
					return root, err
				}
			case sentinelName:
				m.readSentinel = func(dir *os.Root) ([]byte, error) {
					restore(dir.Name())
					return readSentinel(dir)
				}
			default:
				m.lstatIn = func(dir *os.Root, name string) (fs.FileInfo, error) {
					if name == toolName {
						restore(dir.Name())
					}
					return dir.Lstat(name)
				}
			}
			if err := m.Ensure(t.Context()); err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			if !restored {
				t.Fatal("the fault never ran")
			}
			if !exists(filepath.Join(prev, sentinelName)) || !exists(filepath.Join(prev, toolName)) {
				t.Errorf("the sweep removed the copy restored at %s", prev)
			}
			if got := env.countCalls("probe " + filepath.Join(prev, toolName)); got != 0 {
				t.Errorf("the restored copy was probed %d times in the operation that saw it replaced, want none", got)
			}
			if got := m.Version(); got != pinnedVersion {
				t.Errorf("Version() = %q, want the installed pin", got)
			}
		})
	}
}

// TestTheSweepsLastLooksAreNoAbsence pins the scan's last two reads of an
// incomplete version directory, the one that confirms its name still reaches it
// and its custody check: a directory gone at either is no partial install but
// one the scan could not inspect, with the reason that says which.
func TestTheSweepsLastLooksAreNoAbsence(t *testing.T) {
	for at, want := range map[string]string{
		"the second look": "it could not be examined again: ",
		"its custody":     "the directory's custody could not be judged: ",
	} {
		t.Run(at, func(t *testing.T) {
			env := newFakeEnv(t)
			prev := env.placePartial(prevVersion)
			m := env.manager()
			m.lstat = func(path string) (fs.FileInfo, error) {
				if path != prev {
					return os.Lstat(path)
				}
				fi, err := os.Lstat(path)
				if err := os.Rename(prev, filepath.Join(env.root, "away")); err != nil {
					t.Fatalf("Rename: %v", err)
				}
				if at == "the second look" {
					return nil, &fs.PathError{Op: "lstat", Path: path, Err: syscall.ENOENT}
				}
				return fi, err
			}
			inv, err := m.completeVersions()
			if err != nil {
				t.Fatalf("completeVersions: %v", err)
			}
			got := inv.unknown[prevVersion]
			if got == nil || !strings.HasPrefix(got.Error(), want) || !errors.Is(got, fs.ErrNotExist) || slices.Contains(inv.partial, prevVersion) {
				t.Errorf("unknown[%s] = %v, partial = %v, want it uninspected with a reason starting %q, matching fs.ErrNotExist", prevVersion, got, inv.partial, want)
			}
		})
	}
}

// TestAnIncompleteVersionOthersCanWriteIsKept pins that what a version directory
// lacks authorizes the sweep only when no other account can write it, since that
// account could have removed its sentinel: such a directory is kept, a warning
// names it, and a private incomplete one beside it is swept.
func TestAnIncompleteVersionOthersCanWriteIsKept(t *testing.T) {
	logs := captureLogs(t)
	env := newFakeEnv(t)
	shared := env.placePartial(prevVersion)
	if err := os.Chmod(shared, 0o777); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	private := env.placePartial("1.0.0")
	m := env.manager()
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !exists(shared) {
		t.Errorf("the sweep removed %s, which another account can write", shared)
	}
	if exists(private) {
		t.Errorf("the sweep kept %s, an incomplete directory only this process can write", private)
	}
	warned := slices.ContainsFunc(logs.at(slog.LevelWarn, "version"), func(r logRecord) bool {
		return r.attrs["version"] == prevVersion && strings.HasPrefix(r.msg, "not removing an incomplete version directory")
	})
	if !warned {
		t.Errorf("warnings = %q, want one naming the kept directory", logs.messages(slog.LevelWarn))
	}
	if got := m.Version(); got != pinnedVersion {
		t.Errorf("Version() = %q, want the installed pin", got)
	}
}

// TestAnIncompletePinOthersCanWriteIsReplaced pins the pin's own name under that
// rule: the sweep keeps it, and the install replaces it with a verified copy
// only this process can write, as it replaces a pin refused on what was seen.
func TestAnIncompletePinOthersCanWriteIsReplaced(t *testing.T) {
	env := newFakeEnv(t)
	dir := env.placePartial(pinnedVersion)
	marker := filepath.Join(dir, "marker")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	keptToTheFetch := false
	env.onFetch = func(dst io.Writer) error {
		keptToTheFetch = exists(marker)
		_, err := dst.Write(env.archive)
		return err
	}
	m := env.manager()
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !keptToTheFetch {
		t.Errorf("the sweep removed the shared pin directory before the install replaced it")
	}
	if env.fetchCount() != 1 || m.Version() != pinnedVersion {
		t.Errorf("fetches = %d, Version() = %q, want one install serving the pin", env.fetchCount(), m.Version())
	}
	fi, err := os.Stat(dir)
	if err != nil || fi.Mode().Perm()&0o022 != 0 || !exists(filepath.Join(dir, sentinelName)) {
		t.Errorf("Stat(%s) = %v, %v, want a complete copy writable by its owner alone", dir, fi, err)
	}
}

// TestAFailureBeforeTheInstallKeepsThatVersionUnrunAfterIt pins that a version
// directory the operation could not inspect before its install stays out of the
// selection after it: when the published pin then cannot be inspected either,
// the older directory is neither run nor removed, though its second read works.
func TestAFailureBeforeTheInstallKeepsThatVersionUnrunAfterIt(t *testing.T) {
	env := newFakeEnv(t)
	prev := env.placeVersion(prevVersion)
	m := env.manager()
	pinDir := env.versionDir(pinnedVersion)
	m.readSentinel = func(dir *os.Root) ([]byte, error) {
		installed := env.fetchCount() > 0
		if (dir.Name() == prev && !installed) || (dir.Name() == pinDir && installed) {
			return nil, &fs.PathError{Op: "open", Path: sentinelName, Err: syscall.EIO}
		}
		return readSentinel(dir)
	}
	if err := m.Ensure(t.Context()); !errors.Is(err, syscall.EIO) {
		t.Fatalf("Ensure error = %v, want the published pin's EIO", err)
	}
	if got := env.countCalls("probe " + filepath.Join(prev, toolName)); got != 0 {
		t.Errorf("the predecessor was probed %d times after a read of it failed in the same operation, want none", got)
	}
	if !exists(prev) {
		t.Errorf("%s was removed", prev)
	}
	if ready, _ := m.Ready(); ready {
		t.Error("Ready() = true with nothing inspected to serve")
	}
}

// TestARacedSentinelIsNoAbsence pins filesafe's race verdict: a sentinel that
// changed between the check and the open is no answer, whatever the open met,
// absence included. The pin is kept, nothing is installed over it, and Ensure
// answers the race.
func TestARacedSentinelIsNoAbsence(t *testing.T) {
	env := newFakeEnv(t)
	pinDir := env.placeVersion(pinnedVersion)
	env.placeVersion(prevVersion)
	m := env.manager()
	m.readSentinel = func(dir *os.Root) ([]byte, error) {
		if dir.Name() == pinDir {
			return nil, fmt.Errorf("%w: %w", filesafe.ErrRaced, &fs.PathError{Op: "open", Path: filepath.Join(dir.Name(), sentinelName), Err: syscall.ENOENT})
		}
		return readSentinel(dir)
	}
	err := m.Ensure(t.Context())
	if !errors.Is(err, filesafe.ErrRaced) || !errors.Is(err, syscall.ENOENT) || strings.Contains(err.Error(), env.root) {
		t.Fatalf("Ensure error = %v, want the race with the open's ENOENT under it, naming no path", err)
	}
	if env.fetchCount() != 0 || !exists(pinDir) {
		t.Errorf("fetches = %d, pin kept = %v, want no install and the pin kept", env.fetchCount(), exists(pinDir))
	}
}
