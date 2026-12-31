package pin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
	"github.com/cplieger/toolbelt/v3/internal/retain"
)

// lastFieldOfFirstLine reads a version probe's answer: the last
// whitespace-separated field of the first line, and "" when there is none. It
// covers the `<name> <version>` and bare `<version>` shapes.
func lastFieldOfFirstLine(out string) string {
	line, _, _ := strings.Cut(out, "\n")
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return ""
	}
	return fields[len(fields)-1]
}

// selfContained reports whether name in dir is an artifact that keeps working
// on its own: a REGULAR executable file, not a symlink. Lstat, because a
// symlink's target is not what was checked, and the type is checked because a
// directory carries executable bits too. An absent name is not one; any other
// failure to look is returned, reduced, because it says nothing about the file.
func (m *Manager) selfContained(dir *os.Root, name string) (bool, error) {
	fi, err := m.lstatIn(dir, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, oserr.Reduce(err)
	}
	return executableFile(fi), nil
}

// executableFile reports whether fi is a regular file with an executable bit.
func executableFile(fi fs.FileInfo) bool {
	return fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

// probeVersion asks an artifact for its version, bounded.
func (m *Manager) probeVersion(ctx context.Context, bin string) (string, error) {
	out, err := m.runArtifact(ctx, bin, m.cfg.ProbeArgs, probeTimeout)
	if err != nil {
		return "", err
	}
	// A last field that is not a version, such as the path a warning ends in,
	// is no answer: it would reach the error and the log lines as one.
	version := lastFieldOfFirstLine(string(out))
	if version == "" || validateVersion(version) != nil {
		return "", fmt.Errorf("the version probe produced no parseable version at %s", m.rootRel(bin))
	}
	return version, nil
}

// probeUnstarted reports whether a probe failed before the artifact ran (a
// [startError]), which says nothing about the artifact. ENOEXEC is the
// kernel's verdict on the file itself, so it is an answer.
func probeUnstarted(err error) bool {
	_, unstarted := errors.AsType[*startError](err)
	return unstarted && !errors.Is(err, syscall.ENOEXEC)
}

// readSentinel reads the completion sentinel of the version directory dir is
// open on, at most one byte past sentinelMaxBytes, without following a symlink,
// from the descriptor filesafe checked is a regular file.
func readSentinel(dir *os.Root) ([]byte, error) {
	f, _, err := filesafe.OpenRegularInRootNoFollow(dir, sentinelName)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, sentinelMaxBytes+1))
}

// versionDirComplete reports whether the version directory dir is open on is a
// completed install: the sentinel is a plain file naming exactly this version,
// and the primary artifact inside is a self-contained executable. The sentinel
// is checked against the directory's own name, not the pin, so a retained
// predecessor reads as complete. Only what was seen decides: a sentinel that a
// confined Lstat finds absent or not a regular file, a wrong one, or a primary
// that is not self-contained is incomplete. Any failure to look is returned
// instead, so no caller deletes or replaces a directory it could not inspect.
func (m *Manager) versionDirComplete(dir *os.Root, version string) (bool, error) {
	fi, err := m.lstatIn(dir, sentinelName)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, oserr.Failure("its completion sentinel could not be examined", err)
	case !fi.Mode().IsRegular():
		return false, nil
	}
	raw, err := m.readSentinel(dir)
	switch {
	case err != nil:
		return false, oserr.Failure("its completion sentinel could not be read", err)
	case len(raw) > sentinelMaxBytes, strings.TrimSpace(string(raw)) != version:
		return false, nil
	}
	ok, err := m.selfContained(dir, m.primary)
	if err != nil {
		return false, fmt.Errorf("its primary artifact could not be examined: %w", err)
	}
	return ok, nil
}

// activationStage names the check a version directory failed. It exists so selection and
// retention can share ONE set of checks while keeping their own severity and their own
// wording: the same refusal is an exclusion to one caller and a retention decision to the
// other, and those are not the same sentence.
type activationStage uint8

const (
	stageActivatable activationStage = iota // every check passed
	stageUninspectable
	stageProbeFailed
	stageVersionMismatch
)

// activation is what [Manager.activatable] answers: the selection when a version directory
// would be activated, and otherwise the stage that refused it plus what that stage learned.
type activation struct {
	sel      selection
	err      error  // what could not be inspected, or the version probe's error
	bin      string // the primary artifact inside it
	reported string // the version the probe answered
	stage    activationStage
}

// activatable answers the one question selection and retention both ask of a
// complete version directory: would this be activated? One predicate, so a check
// added to selection cannot silently miss retention, which prunes on this answer.
// It reports and does not log.
func (m *Manager) activatable(ctx context.Context, version string) activation {
	dir := m.versionDir(version)
	bin := filepath.Join(dir, m.primary)
	got, err := m.probeVersion(ctx, bin)
	switch {
	case probeUnstarted(err):
		return activation{stage: stageUninspectable, bin: bin, err: fmt.Errorf("its version probe could not start: %w", err)}
	case err != nil:
		return activation{stage: stageProbeFailed, bin: bin, err: err, reported: got}
	case got != version:
		return activation{stage: stageVersionMismatch, bin: bin, reported: got}
	}
	return activation{
		stage: stageActivatable,
		bin:   bin,
		sel:   selection{version: version, dir: dir, bin: bin},
	}
}

// predecessorRole classifies one complete predecessor through
// [Manager.activatable], and logs why when it is not a fallback. One that could
// not be inspected is immune. A replaced artifact is prunable: it can never serve and
// its sentinel is false.
func (m *Manager) predecessorRole(ctx context.Context, version string) retain.Role {
	a := m.activatable(ctx, version)
	if a.err != nil && isStopped(ctx) {
		return retain.Immune
	}
	switch a.stage {
	case stageUninspectable:
		m.warnUninspectable(version, a.err)
		return retain.Immune
	case stageProbeFailed:
		m.log.Warn("pin.version.not_counted", "detail", "A version from before does not answer, so it does not count as the one to fall back on.",
			"package", m.cfg.Name, "version", version, "reason", a.err.Error())
		return retain.Immune
	case stageVersionMismatch:
		m.log.Error("pin.version.mismatched", "detail", "A program answers with another version than the one installed in its folder, so it was replaced since, and the folder is to be deleted.",
			"package", m.cfg.Name, "version", version, "reported", a.reported, "path", m.rootRel(a.bin))
		return retain.Prunable
	case stageActivatable:
		return retain.Fallback
	}
	return retain.Immune
}

// warnUninspectable is the one line for a version directory an operation could
// not inspect, which it neither activates, replaces nor deletes.
func (m *Manager) warnUninspectable(version string, err error) {
	m.log.Warn("pin.version.not_checked", "detail", "A version could not be checked, so it is not used and its folder is left as it is.",
		"package", m.cfg.Name, "version", version, "reason", err.Error())
}

// inventory is what one scan of the versions directory established: the
// complete version directories in retain.Order, the ones it could not inspect,
// by name, with why, partial, the directories it proved incomplete plus the
// staging trees, which the partial sweep removes, and foreign, the incomplete
// ones it keeps because they hold more than a cut-short removal leaves.
type inventory struct {
	unknown  map[string]error
	complete []retain.Entry
	partial  []string
	foreign  []string
}

// completeVersions scans the versions directory, which every operation makes
// first ([Manager.makeTree]), so a listing that fails, absence included, is an
// error, never an empty inventory: an install or a prune would act on what it
// could not see.
func (m *Manager) completeVersions() (inventory, error) {
	inv := inventory{unknown: map[string]error{}}
	entries, err := m.readDir(m.versionsDir)
	if err != nil {
		return inv, oserr.Failure("the installation root could not be listed", err)
	}
	for _, e := range entries {
		name := e.Name()
		switch {
		case !e.IsDir():
			continue
		case strings.HasPrefix(name, stagePrefix):
			inv.partial = append(inv.partial, name)
			continue
		case validateVersion(name) != nil:
			// A dot-prefixed entry or a name no pin could carry is never a version:
			// its path would reach PATH unchecked, so it is not even probed.
			continue
		}
		found, err := m.inspectVersion(name)
		switch {
		case err != nil:
			inv.unknown[name] = err
		case found.complete:
			inv.complete = append(inv.complete, retain.Entry{Name: name, Activated: found.activated})
		case found.foreign:
			inv.foreign = append(inv.foreign, name)
		default:
			inv.partial = append(inv.partial, name)
		}
	}
	inv.complete = retain.Order(inv.complete)
	return inv, nil
}

// inspection is what [Manager.inspectVersion] learned of one version directory:
// whether it is complete and, when it is, its last activation, which is its
// mtime. foreign is set for an incomplete one that no cut-short removal leaves.
type inspection struct {
	activated time.Time
	complete  bool
	foreign   bool
}

// inspectVersion inspects one listed version directory through one os.Root
// opened on it, so every read is of the same directory. A failure to open or
// examine it, absence included, is a failure to look: a directory gone since
// the listing may be back before the sweep.
func (m *Manager) inspectVersion(version string) (inspection, error) {
	path := m.versionDir(version)
	dir, err := m.openVersion(path)
	if err != nil {
		return inspection{}, oserr.Failure("it could not be opened", err)
	}
	defer dir.Close()
	opened, err := m.lstatIn(dir, ".")
	if err != nil {
		return inspection{}, oserr.Failure("it could not be examined", err)
	}
	complete, err := m.versionDirComplete(dir, version)
	if err != nil {
		return inspection{}, err
	}
	entries, err := listDir(dir)
	if err != nil {
		return inspection{}, oserr.Failure("it could not be listed", err)
	}
	// What was read decides only while the name still reaches it: the sweep
	// removes the name, and selection runs what it finds there.
	now, err := m.lstat(path)
	switch {
	case err != nil:
		return inspection{}, oserr.Failure("it could not be examined again", err)
	case !os.SameFile(now, opened):
		return inspection{}, errReplaced
	}
	if complete {
		return inspection{complete: true, activated: opened.ModTime()}, nil
	}
	// Publish is one rename and a removal takes the artifact first (removeVersion),
	// so all this package leaves of a version is its sentinel. Anything else is a
	// person's, such as a copy whose sentinel names the version it was made of.
	foreign := slices.ContainsFunc(entries, func(e fs.DirEntry) bool {
		return e.Name() != sentinelName || !e.Type().IsRegular()
	})
	return inspection{foreign: foreign}, nil
}

// errReplaced is the scan's answer for a version directory whose name reaches
// another directory once it was read.
var errReplaced = errors.New("it was replaced while it was read")

// choice is what selection decided: the version to activate when there is one,
// and what it could not inspect. unknown holds every version directory whose
// inspection failed, in the scan or in its activation checks: none is activated,
// replaced or deleted, and none counts towards retention. pinErr is the pin's
// own inspection failure, or the scan's: the pin is then not reinstalled, since
// an install replaces its directory.
type choice struct {
	unknown map[string]error
	pinErr  error
	sel     selection
	ok      bool
}

// inspectErr is why nothing could be activated when inspection failed: the
// pin's failure, else the failure of the first version directory by name, else
// nil.
func (c *choice) inspectErr() error {
	if c.pinErr != nil {
		return c.pinErr
	}
	names := slices.Sorted(maps.Keys(c.unknown))
	if len(names) == 0 {
		return nil
	}
	return fmt.Errorf("version directory %s could not be inspected: %w", names[0], c.unknown[names[0]])
}

// selectActive is [Manager.selectFrom] on a fresh scan.
func (m *Manager) selectActive(ctx context.Context) choice {
	inv, err := m.completeVersions()
	return m.selectFrom(ctx, &inv, err)
}

// selectFrom picks the version to run from inv, the scan the caller made, or
// from nothing when that scan's listing failed (scanErr): the pin when it is
// activatable, else the most recently activated other complete version, else
// none. A sentinel is not proof: each candidate's primary artifact must answer
// the version its directory claims, and one that does not is removed, so the
// pin reinstalls and no false sentinel stays behind. The checks live in
// [Manager.activatable]; the wording and severity stay here.
func (m *Manager) selectFrom(ctx context.Context, inv *inventory, scanErr error) choice {
	if scanErr != nil {
		return choice{pinErr: scanErr}
	}
	c := choice{unknown: inv.unknown}
	for _, name := range slices.Sorted(maps.Keys(inv.unknown)) {
		m.warnUninspectable(name, inv.unknown[name])
	}
	for _, version := range preferPin(inv.complete, m.cfg.Version) {
		a := m.activatable(ctx, version)
		if a.stage == stageActivatable {
			c.sel, c.ok = a.sel, true
			break
		}
		if isStopped(ctx) {
			break
		}
		m.exclude(version, &a, c.unknown)
	}
	if err, ok := c.unknown[m.cfg.Version]; ok {
		c.pinErr = fmt.Errorf("version directory %s could not be inspected: %w", m.cfg.Version, err)
	}
	return c
}

// exclude reports why selection passes over version, records an inspection
// failure in unknown, and removes a directory whose artifact answers another
// version.
func (m *Manager) exclude(version string, a *activation, unknown map[string]error) {
	switch a.stage {
	case stageUninspectable:
		unknown[version] = a.err
		m.warnUninspectable(version, a.err)
	case stageProbeFailed:
		m.log.Warn("pin.version.no_answer", "detail", "A version does not answer when it is started, so it is not used.",
			"package", m.cfg.Name, "version", version, "path", m.rootRel(a.bin), "reason", a.err.Error())
	case stageVersionMismatch:
		m.log.Error("pin.version.mismatched", "detail", "A program answers with another version than the one installed in its folder, so it was replaced since, and the folder is to be deleted.",
			"package", m.cfg.Name, "version", version, "reported", a.reported,
			"path", m.rootRel(a.bin))
		m.removeUnderRoot([]string{version})
	case stageActivatable:
	}
}

// preferPin returns the entries' names with pin first (when present) and the
// rest in the given order, so the pinned version is always tried first.
func preferPin(entries []retain.Entry, pin string) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Name == pin {
			out = append(out, e.Name)
		}
	}
	for _, e := range entries {
		if e.Name != pin {
			out = append(out, e.Name)
		}
	}
	return out
}

// pruneSuperseded removes the version directories retain.Victims names, then
// syncs the installation root so the removals are durable. Failures warn: disk
// hygiene must not brick a start. A predecessor counts towards the one kept only
// when it would survive selection (see predecessorRole). Until that one is found,
// a predecessor selection refuses for a state this library did not create is
// spared as evidence and a replaced artifact is pruned; after it, every
// predecessor goes. A directory this operation could not inspect, in selection
// (unknown) or in this scan, is never a victim.
func (m *Manager) pruneSuperseded(ctx context.Context, active string, unknown map[string]error) {
	inv, err := m.completeVersions()
	if err != nil {
		m.log.Warn("pin.cleanup.skipped", "detail", "Versions that are no longer needed are not deleted, because the folder they are in could not be read.",
			"package", m.cfg.Name, "reason", err.Error())
		return
	}
	for _, name := range slices.Sorted(maps.Keys(inv.unknown)) {
		if _, seen := unknown[name]; !seen {
			m.warnUninspectable(name, inv.unknown[name])
		}
	}
	candidates := slices.DeleteFunc(inv.complete, func(e retain.Entry) bool {
		_, skip := unknown[e.Name]
		return skip
	})
	victims := retain.Victims(candidates, active, retainPredecessors, func(name string) retain.Role {
		return m.predecessorRole(ctx, name)
	})
	if len(victims) == 0 {
		return
	}
	removed := m.removeUnderRoot(victims)
	if removed == 0 {
		return
	}
	m.log.Info("pin.cleanup.done", "detail", "Versions that are no longer needed are deleted.",
		"package", m.cfg.Name, "removed", removed, "active", active, "retain", retainPredecessors)
	if err := m.syncDir(m.versionsDir); err != nil {
		m.log.Warn("pin.cleanup.not_durable", "detail", "Versions that are no longer needed are deleted, but the disk did not confirm it.",
			"package", m.cfg.Name, "reason", oserr.Reduce(err).Error())
	}
}

// prunePartials removes what inv proved is incomplete: version directories an
// interrupted install left, and orphan staging trees. It runs on the scan
// selection then reads, so a partial directory is never a candidate and one
// that scan could not inspect is kept and reported there; a foreign one is kept
// and reported here. It runs while no staging tree of
// this manager exists: a pass of Ensure holds opSem and creates its stage later.
func (m *Manager) prunePartials(inv *inventory) {
	for _, name := range inv.foreign {
		m.log.Warn("pin.folder.kept", "detail", "A folder that is no complete version is left alone, since it may be somebody's own.",
			"package", m.cfg.Name, "dir", m.rootRel(m.versionDir(name)))
	}
	if removed := m.removeUnderRoot(inv.partial); removed > 0 {
		m.log.Info("pin.cleanup.unfinished_removed", "detail", "What unfinished installations left is deleted.",
			"package", m.cfg.Name, "removed", removed)
	}
}

// removeUnderRoot deletes the named entries through an os.Root confined to the
// installation root, so a symlinked or otherwise redirected entry cannot make a
// delete escape the tree. It returns how many were removed.
func (m *Manager) removeUnderRoot(names []string) int {
	if len(names) == 0 {
		return 0
	}
	root, err := os.OpenRoot(m.versionsDir)
	if err != nil {
		m.log.Warn("pin.cleanup.skipped", "detail", "Folders that are no longer needed are not deleted, because the one they are in could not be opened.",
			"package", m.cfg.Name, "reason", oserr.Reduce(err).Error())
		return 0
	}
	defer root.Close()
	removed := 0
	for _, name := range names {
		if err := m.removeVersion(root, name); err != nil {
			m.log.Warn("pin.cleanup.failed", "detail", "A folder that is no longer needed could not be deleted.",
				"package", m.cfg.Name, "entry", name, "reason", oserr.Reduce(err).Error())
			continue
		}
		removed++
	}
	return removed
}

// removeVersion removes the directory name in root, a version or a staging
// tree, its artifact first: a removal cut short after it leaves a directory
// that inspectVersion tells from a person's.
func (m *Manager) removeVersion(root *os.Root, name string) error {
	if err := root.Remove(filepath.Join(name, m.primary)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return root.RemoveAll(name)
}
