//go:build linux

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

// failingInfo is a directory entry whose Info fails, as a racing remount or a
// failing disk makes it.
type failingInfo struct{ fs.DirEntry }

func (failingInfo) Info() (fs.FileInfo, error) {
	return nil, &fs.PathError{Op: "lstat", Path: "entry", Err: syscall.EIO}
}

// TestAVersionDirectoryItCouldNotReadIsNeverReadAsIncomplete pins the
// could-not-look rule at its most destructive sites. A read about the pin's
// directory that fails for a reason other than absence says nothing about it:
// the partial sweep keeps it, selection neither activates nor reinstalls it, the
// verified predecessor serves, and Ensure answers with the reason, which names no
// path. Rescan then serves the predecessor and its prune spares the pin.
func TestAVersionDirectoryItCouldNotReadIsNeverReadAsIncomplete(t *testing.T) {
	faults := map[string]func(t *testing.T, env *fakeEnv, m *Manager){
		"its sentinel read fails": func(_ *testing.T, env *fakeEnv, m *Manager) {
			sentinel := filepath.Join(env.versionDir(pinnedVersion), sentinelName)
			m.readSentinel = func(path string) ([]byte, error) {
				if path == sentinel {
					return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.EIO}
				}
				return readSentinel(path)
			}
		},
		"its installed binary cannot be examined": func(_ *testing.T, env *fakeEnv, m *Manager) {
			bin := filepath.Join(env.versionDir(pinnedVersion), toolName)
			m.lstat = func(path string) (fs.FileInfo, error) {
				if path == bin {
					return nil, &fs.PathError{Op: "lstat", Path: path, Err: syscall.EIO}
				}
				return os.Lstat(path)
			}
		},
		"its directory entry cannot be described": func(_ *testing.T, env *fakeEnv, m *Manager) {
			m.readDir = func(path string) ([]fs.DirEntry, error) {
				entries, err := os.ReadDir(path)
				if path != env.versionsRoot() {
					return entries, err
				}
				for i, e := range entries {
					if e.Name() == pinnedVersion {
						entries[i] = failingInfo{e}
					}
				}
				return entries, err
			}
		},
	}
	for name, fault := range faults {
		t.Run(name, func(t *testing.T) {
			env := newFakeEnv(t)
			pinDir := env.placeVersion(pinnedVersion)
			env.placeVersion(prevVersion)
			m := env.manager()
			fault(t, env, m)

			err := m.Ensure(t.Context())
			if !errors.Is(err, syscall.EIO) || !strings.Contains(err.Error(), "could not be inspected") || strings.Contains(err.Error(), env.root) {
				t.Fatalf("Ensure error = %v, want the pin's inspection failure, matching EIO and naming no path", err)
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

// TestAnUnlistableInstallationRootIsNotAnEmptyOne pins the inventory's listing: a
// versions directory that exists and cannot be listed is not an empty one. Ensure
// installs nothing over what it could not see, Rescan answers the listing's
// reason rather than ErrNoVersion, and neither deletes anything.
func TestAnUnlistableInstallationRootIsNotAnEmptyOne(t *testing.T) {
	for _, op := range []string{"Ensure", "Rescan"} {
		t.Run(op, func(t *testing.T) {
			env := newFakeEnv(t)
			pinDir := env.placeVersion(pinnedVersion)
			m := env.manager()
			m.readDir = func(path string) ([]fs.DirEntry, error) {
				if path == env.versionsRoot() {
					return nil, &fs.PathError{Op: "readdirent", Path: path, Err: syscall.EIO}
				}
				return os.ReadDir(path)
			}
			var err error
			if op == "Ensure" {
				err = m.Ensure(t.Context())
			} else {
				_, err = m.Rescan(t.Context())
			}
			if !errors.Is(err, syscall.EIO) || errors.Is(err, ErrNoVersion) || strings.Contains(err.Error(), env.root) {
				t.Errorf("%s error = %v, want the listing's EIO naming no path, never ErrNoVersion", op, err)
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
// install whose published directory then cannot be inspected: the selection
// that follows serves the predecessor, and Ensure returns that failure rather
// than success on an older version.
func TestAPinPublishedButNotInspectableIsNoSuccess(t *testing.T) {
	env := newFakeEnv(t)
	env.placeVersion(prevVersion)
	m := env.manager()
	sentinel := filepath.Join(env.versionDir(pinnedVersion), sentinelName)
	m.readSentinel = func(path string) ([]byte, error) {
		if path == sentinel && env.fetchCount() > 0 {
			return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.EIO}
		}
		return readSentinel(path)
	}
	err := m.Ensure(t.Context())
	if !errors.Is(err, syscall.EIO) || !strings.Contains(err.Error(), "could not be inspected") {
		t.Fatalf("Ensure error = %v, want the published pin's inspection failure", err)
	}
	if env.fetchCount() != 1 {
		t.Errorf("fetches = %d, want the one install", env.fetchCount())
	}
	if got := m.Version(); got != prevVersion {
		t.Errorf("Version() = %q, want the predecessor %q serving", got, prevVersion)
	}
	if !exists(env.versionDir(pinnedVersion)) {
		t.Errorf("the published pin was deleted")
	}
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
	sentinel := filepath.Join(older, sentinelName)
	m.readSentinel = func(path string) ([]byte, error) {
		if path == sentinel && env.fetchCount() == 0 {
			return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.EIO}
		}
		return readSentinel(path)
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
	env.onFetch = func(dst io.Writer) error {
		probesBefore = env.countCalls("probe " + bin)
		_, err := dst.Write(env.archive)
		return err
	}
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if env.fetchCount() != 1 {
		t.Errorf("fetches = %d, want 1: a wide pin is reinstalled", env.fetchCount())
	}
	if probesBefore != 0 {
		t.Errorf("the refused copy was probed %d times before the reinstall, want none", probesBefore)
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
	sentinel := filepath.Join(pinDir, sentinelName)
	failed := false
	m.readSentinel = func(path string) ([]byte, error) {
		if path == sentinel && !failed {
			failed = true
			return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.EIO}
		}
		return readSentinel(path)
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

// TestAVanishedEntryIsNeitherSweptNorSelected pins the scan's third answer for a
// complete directory whose entry is gone by the time its activation time is
// read: it is no partial install, so the sweep leaves it, and no candidate.
func TestAVanishedEntryIsNeitherSweptNorSelected(t *testing.T) {
	env := newFakeEnv(t)
	prev := env.placeVersion(prevVersion)
	m := env.manager()
	m.readDir = func(path string) ([]fs.DirEntry, error) {
		entries, err := os.ReadDir(path)
		if path != env.versionsRoot() {
			return entries, err
		}
		for i, e := range entries {
			if e.Name() == prevVersion {
				entries[i] = vanishedInfo{e}
			}
		}
		return entries, err
	}
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !exists(prev) {
		t.Errorf("the sweep deleted %s, whose entry the scan saw vanish", prev)
	}
	if got := m.Version(); got != pinnedVersion {
		t.Errorf("Version() = %q, want the installed pin", got)
	}
}

// vanishedInfo is a directory entry whose Info finds it gone.
type vanishedInfo struct{ fs.DirEntry }

func (vanishedInfo) Info() (fs.FileInfo, error) {
	return nil, &fs.PathError{Op: "lstat", Path: "entry", Err: syscall.ENOENT}
}

// TestAFailureBeforeTheInstallKeepsThatVersionUnrunAfterIt pins that a version
// directory the operation could not inspect before its install stays out of the
// selection after it: when the published pin then cannot be inspected either,
// the older directory is neither run nor removed, though its second read works.
func TestAFailureBeforeTheInstallKeepsThatVersionUnrunAfterIt(t *testing.T) {
	env := newFakeEnv(t)
	prev := env.placeVersion(prevVersion)
	m := env.manager()
	prevSentinel := filepath.Join(prev, sentinelName)
	pinSentinel := filepath.Join(env.versionDir(pinnedVersion), sentinelName)
	m.readSentinel = func(path string) ([]byte, error) {
		installed := env.fetchCount() > 0
		if (path == prevSentinel && !installed) || (path == pinSentinel && installed) {
			return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.EIO}
		}
		return readSentinel(path)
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
	sentinel := filepath.Join(pinDir, sentinelName)
	m.readSentinel = func(path string) ([]byte, error) {
		if path == sentinel {
			return nil, fmt.Errorf("%w: %w", filesafe.ErrRaced, &fs.PathError{Op: "open", Path: path, Err: syscall.ENOENT})
		}
		return readSentinel(path)
	}
	err := m.Ensure(t.Context())
	if !errors.Is(err, filesafe.ErrRaced) || strings.Contains(err.Error(), env.root) {
		t.Fatalf("Ensure error = %v, want the race, naming no path", err)
	}
	if env.fetchCount() != 0 || !exists(pinDir) {
		t.Errorf("fetches = %d, pin kept = %v, want no install and the pin kept", env.fetchCount(), exists(pinDir))
	}
}
