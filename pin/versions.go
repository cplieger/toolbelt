//go:build linux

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

	"github.com/cplieger/go/filesafe"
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
		return false, filesafe.ReduceOSError(err)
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

// errNotSentinel is readSentinel's answer for a sentinel name that holds
// something other than a regular file: a symlink, a directory, a device.
var errNotSentinel = errors.New("not a regular file")

// readSentinel reads the completion sentinel of the version directory dir is
// open on, at most one byte past sentinelMaxBytes, without following it: a
// symlink or anything but a regular file is refused before any open
// (errNotSentinel), and the descriptor it checked is what it reads.
func readSentinel(dir *os.Root) ([]byte, error) {
	f, _, err := filesafe.OpenRegularInRootNoFollow(dir, sentinelName)
	switch {
	case errors.Is(err, filesafe.ErrSymlinkTarget), errors.Is(err, filesafe.ErrNotRegular):
		return nil, errNotSentinel
	case err != nil:
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, sentinelMaxBytes+1))
}

// versionDirComplete reports whether the version directory dir is open on is a
// completed install: the sentinel is a plain file naming exactly this version,
// and the primary artifact inside is a self-contained executable. The sentinel
// is checked against the directory's own name, not the pin, so a retained
// predecessor reads as complete. Only what was seen decides: an absent or wrong
// sentinel or primary is incomplete, and a failure to look is returned instead,
// so no caller deletes or replaces a directory it could not inspect.
func (m *Manager) versionDirComplete(dir *os.Root, version string) (bool, error) {
	raw, err := m.readSentinel(dir)
	switch {
	case errors.Is(err, filesafe.ErrRaced):
		// The sentinel changed between filesafe's check and its open: whatever the
		// open then met, absence included, is no answer.
		return false, fmt.Errorf("its completion sentinel could not be read: %w: %w", filesafe.ErrRaced, filesafe.ReduceOSError(err))
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, errNotSentinel):
		return false, nil
	case err != nil:
		return false, osFailure("its completion sentinel could not be read", err)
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
	stageUntrusted
	stageUninspectable
	stageWideEntry
	stageProbeFailed
	stageVersionMismatch
)

// activation is what [Manager.activatable] answers: the selection when a version directory
// would be activated, and otherwise the stage that refused it plus what that stage learned.
type activation struct {
	sel      selection
	err      error  // what could not be inspected, or the version probe's error
	dir      string // the version directory, once trust let it be computed
	bin      string // the primary artifact inside it, once the probe was reached
	entry    string // wideArtifact's offender: an entry name, or "." for the directory itself
	refusal  error  // why that entry is not provably private, naming no path
	reported string // the version the probe answered
	stage    activationStage
}

// activatable answers the one question selection and retention both ask of a
// complete version directory: would this be activated? One predicate, so a check
// added to selection cannot silently miss retention, which prunes on this answer.
// trusted comes first because probeVersion EXECUTES the artifact: retention must
// not run a binary selection declined. It reports and does not log. Its callers
// run under a clean custody verdict: every operation ends at a refused one.
func (m *Manager) activatable(ctx context.Context, version string) activation {
	if !m.trusted(version) {
		return activation{stage: stageUntrusted}
	}
	dir := m.versionDir(version)
	entry, refusal, err := m.wideArtifact(dir)
	switch {
	case err != nil:
		return activation{stage: stageUninspectable, dir: dir, err: err}
	case entry != "":
		return activation{stage: stageWideEntry, dir: dir, entry: entry, refusal: refusal}
	}
	bin := filepath.Join(dir, m.primary)
	got, err := m.probeVersion(ctx, bin)
	switch {
	case probeUnstarted(err):
		return activation{stage: stageUninspectable, dir: dir, bin: bin, err: fmt.Errorf("its version probe could not start: %w", err)}
	case err != nil:
		return activation{stage: stageProbeFailed, dir: dir, bin: bin, err: err, reported: got}
	case got != version:
		return activation{stage: stageVersionMismatch, dir: dir, bin: bin, reported: got}
	}
	return activation{
		stage: stageActivatable,
		dir:   dir,
		bin:   bin,
		sel:   selection{version: version, dir: dir, bin: bin},
	}
}

// predecessorRole classifies one complete predecessor through
// [Manager.activatable], and logs why when it is not a fallback. An untrusted
// directory is this deployment's own earlier install, which no process will ever
// activate (installed is per-process), so it is prunable. One that could not be
// inspected is immune. A replaced artifact is prunable: it can never serve and
// its sentinel is false.
func (m *Manager) predecessorRole(ctx context.Context, version string) retain.Role {
	a := m.activatable(ctx, version)
	switch a.stage {
	case stageUntrusted:
		m.log.Info("pruning a version directory no process can activate: this process did not install it and the tree is declared untrusted, so it is neither a fallback nor evidence",
			"package", m.cfg.Name, "version", version)
		return retain.Prunable
	case stageUninspectable:
		m.warnUninspectable(version, a.err)
		return retain.Immune
	case stageWideEntry:
		m.log.Warn("not counting a version directory towards retention: selection would refuse it because it, or an entry in it, is not provably private to this process",
			"package", m.cfg.Name, "version", version, "offender", a.entry, "reason", a.refusal.Error())
		return retain.Immune
	case stageProbeFailed:
		m.log.Warn("not counting a version directory towards retention: it would not survive selection's version probe",
			"package", m.cfg.Name, "version", version, "reason", a.err.Error())
		return retain.Immune
	case stageVersionMismatch:
		m.log.Error("pruning a version directory: its artifact reports a different version than the directory and sentinel claim, so the install was replaced or tampered with",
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
	m.log.Warn("not activating, replacing or deleting a version directory: it could not be inspected",
		"package", m.cfg.Name, "version", version, "reason", err.Error())
}

// inventory is what one scan of the versions directory established: the
// complete version directories in retain.Order, the ones it could not inspect,
// by name, with why, partial, the directories it proved incomplete plus the
// staging trees, which the partial sweep removes, and shared, the incomplete
// ones it keeps because another account can write them, with the refusal.
type inventory struct {
	unknown  map[string]error
	shared   map[string]error
	complete []retain.Entry
	partial  []string
}

// completeVersions scans the versions directory. One that does not exist is an
// empty inventory; one that cannot be listed is an error, never an empty
// inventory, since an install or a prune would act on what it could not see.
func (m *Manager) completeVersions() (inventory, error) {
	inv := inventory{unknown: map[string]error{}, shared: map[string]error{}}
	entries, err := m.readDir(m.versionsDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return inv, nil
	case err != nil:
		return inv, osFailure("the installation root could not be listed", err)
	}
	for _, e := range entries {
		name := e.Name()
		switch {
		case strings.HasPrefix(name, stagePrefix):
			inv.partial = append(inv.partial, name)
			continue
		case !e.IsDir(), validateVersion(name) != nil:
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
		case found.refusal != nil:
			inv.shared[name] = found.refusal
		default:
			inv.partial = append(inv.partial, name)
		}
	}
	inv.complete = retain.Order(inv.complete)
	return inv, nil
}

// inspection is what [Manager.inspectVersion] learned of one version directory:
// whether it is complete and, when it is, its last activation, which is its
// mtime. refusal is set for an incomplete one another account can write.
type inspection struct {
	activated time.Time
	refusal   error
	complete  bool
}

// inspectVersion inspects one listed version directory through one os.Root
// opened on it, so every read is of the same directory. A failure to open or
// examine it, absence included, is a failure to look: a directory gone since
// the listing may be back before the sweep.
func (m *Manager) inspectVersion(version string) (inspection, error) {
	path := m.versionDir(version)
	dir, err := m.openVersion(path)
	if err != nil {
		return inspection{}, osFailure("it could not be opened", err)
	}
	defer dir.Close()
	opened, err := m.lstatIn(dir, ".")
	if err != nil {
		return inspection{}, osFailure("it could not be examined", err)
	}
	complete, err := m.versionDirComplete(dir, version)
	switch {
	case err != nil:
		return inspection{}, err
	case complete:
		return inspection{complete: true, activated: opened.ModTime()}, nil
	}
	// What the directory lacks authorizes the sweep only while its name still
	// reaches the directory read, since the sweep removes the name, and only when
	// no other account can write it, which could have removed its sentinel.
	now, err := m.lstat(path)
	switch {
	case err != nil:
		return inspection{}, osFailure("it could not be examined again", err)
	case !os.SameFile(now, opened):
		return inspection{}, errReplaced
	}
	refusal, unjudged := m.entryCustody(path)
	switch {
	case unjudged != nil:
		return inspection{}, fmt.Errorf("the directory's custody could not be judged: %w", unjudged)
	case refusal != nil:
		return inspection{refusal: refusal}, nil
	}
	return inspection{}, nil
}

// errReplaced is the scan's answer for an incomplete version directory whose
// name reaches another directory once it was read: what the scan read is not
// what the sweep would remove.
var errReplaced = errors.New("it was replaced while it was read")

// trusted reports whether a version directory may be activated in a tree whose
// custody verdict is clean, which every caller has established. Under
// [Config.Untrusted] only a version this process published from a verified
// archive is: that proves a publish, not unchanged bytes, which is the strongest
// claim available there.
func (m *Manager) trusted(version string) bool {
	if !m.cfg.Untrusted {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.installed[version]
}

// wideArtifact returns the first entry in dir that is not provably private to
// this process and filesafe's refusal of it ("." is the directory itself), or ""
// when every one is. It judges the directory and each non-directory entry in it,
// not only the primary: PathEntry puts the whole directory on PATH, where an
// entry beside the primary resolves by bare name. A failed listing, an entry or
// access list it could not judge, and a listing without the primary are no
// finding and come back as err: the primary runs only once judged. Neither
// names a path.
func (m *Manager) wideArtifact(dir string) (name string, refusal, err error) {
	refusal, unjudged := m.entryCustody(dir)
	switch {
	case unjudged != nil:
		return "", nil, fmt.Errorf("the directory's custody could not be judged: %w", unjudged)
	case refusal != nil:
		return ".", refusal, nil
	}
	entries, err := m.readDir(dir)
	if err != nil {
		return "", nil, osFailure("the directory could not be listed", err)
	}
	judgedPrimary := false
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		refusal, unjudged := m.entryCustody(filepath.Join(dir, e.Name()))
		switch {
		case unjudged != nil:
			return "", nil, fmt.Errorf("the custody of its entry %s could not be judged: %w", e.Name(), unjudged)
		case refusal != nil:
			return e.Name(), refusal, nil
		}
		judgedPrimary = judgedPrimary || e.Name() == m.primary
	}
	if !judgedPrimary {
		return "", nil, errPrimaryUnlisted
	}
	return "", nil, nil
}

// errPrimaryUnlisted is wideArtifact's answer for a directory whose listing
// does not hold the primary as a file, although an earlier read found it.
var errPrimaryUnlisted = errors.New("its listing does not hold the primary artifact")

// entryCustody is filesafe's CheckCustodyEntry verdict on path, split in two: a
// refusal, which is a finding about the entry, and unjudged, filesafe's own
// verdict when it could not examine the entry or judge its access list, which is
// not a finding.
func (m *Manager) entryCustody(path string) (refusal, unjudged error) {
	verdict := m.trust.CheckCustodyEntry(path)
	if ce, ok := errors.AsType[*filesafe.CustodyError](verdict); ok && (ce.Kind == filesafe.CustodyExamine || ce.Kind == filesafe.CustodyUnreadable) {
		return nil, verdict
	}
	if verdict != nil {
		return fmt.Errorf("fails the custody check: %w", verdict), nil
	}
	return nil, nil
}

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
// [Manager.activatable]; the wording and severity stay here. Its callers run
// under a clean custody verdict.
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
			if m.cfg.Untrusted {
				m.log.Error("activating a version on degraded evidence: Config.Untrusted declares this tree shared, so all that is known is that this process published this version from a verified archive earlier, not that its artifact is unchanged since",
					"package", m.cfg.Name, "version", version)
			}
			c.sel, c.ok = a.sel, true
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
	case stageUntrusted:
		m.log.Warn("ignoring an existing version directory because this process does not exclusively control the installation tree; only a freshly verified install may be activated",
			"package", m.cfg.Name, "version", version, "untrusted", true)
	case stageUninspectable:
		unknown[version] = a.err
		m.warnUninspectable(version, a.err)
	case stageWideEntry:
		if a.entry == "." {
			m.log.Error("excluding a version directory: the directory itself is not provably private to this process, so any entry in it can be replaced whatever its own mode says",
				"package", m.cfg.Name, "version", version, "dir", m.rootRel(a.dir), "reason", a.refusal.Error())
		} else {
			m.log.Error("excluding a version directory: an entry in it is not provably private to this process, so it is a file this process may execute and cannot vouch for",
				"package", m.cfg.Name, "version", version, "entry", a.entry, "reason", a.refusal.Error())
		}
	case stageProbeFailed:
		m.log.Warn("excluding a version directory: its artifact did not answer the version probe",
			"package", m.cfg.Name, "version", version, "path", m.rootRel(a.bin), "reason", a.err.Error())
	case stageVersionMismatch:
		m.log.Error("removing a version directory: its artifact reports a different version than the directory and sentinel claim, so the install was replaced or tampered with",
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
		m.log.Warn("skipping the retention prune: the installation root could not be listed",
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
	m.log.Info("pruned superseded versions",
		"package", m.cfg.Name, "removed", removed, "active", active, "retain", retainPredecessors)
	if err := m.syncDir(m.versionsDir); err != nil {
		m.log.Warn("failed to sync the installation root after pruning",
			"package", m.cfg.Name, "reason", osReason(err))
	}
}

// prunePartials removes what inv proved is incomplete: version directories an
// interrupted install left, and orphan staging trees. It runs on the scan
// selection then reads, so a partial directory is never a candidate and one
// that scan could not inspect is kept and reported there; one another account
// can write is kept and reported here. It runs under a clean custody verdict
// while no staging tree of this manager exists: Ensure holds opSem and
// creates its stage later.
func (m *Manager) prunePartials(inv *inventory) {
	for _, name := range slices.Sorted(maps.Keys(inv.shared)) {
		m.log.Warn("not removing an incomplete version directory: it is not provably private to this process, so another account may have removed what it lacks",
			"package", m.cfg.Name, "version", name, "reason", inv.shared[name].Error())
	}
	if removed := m.removeUnderRoot(inv.partial); removed > 0 {
		m.log.Info("removed incomplete install directories",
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
		m.log.Warn("failed to open the installation root for pruning",
			"package", m.cfg.Name, "reason", osReason(err))
		return 0
	}
	defer root.Close()
	removed := 0
	for _, name := range names {
		if err := root.RemoveAll(name); err != nil {
			m.log.Warn("failed to remove an install directory",
				"package", m.cfg.Name, "entry", name, "reason", osReason(err))
			continue
		}
		removed++
	}
	return removed
}
