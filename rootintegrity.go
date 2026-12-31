package toolbelt

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cplieger/go/core/pathinside"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// Root integrity: New refuses a managed directory that is no directory or
// leads out of ToolsDir, because an install or a prune through it would change
// files outside the folder the operator named. Who else can write to the tree
// is the operator's to decide and only warned of.

// RootIntegrityFinding is one managed root that failed the integrity
// check, and why.
type RootIntegrityFinding struct {
	// Path names the offending directory: "ConfigDir" or "ToolsDir" for
	// those roots, or a directory beneath ToolsDir by its path relative to
	// ToolsDir, such as "bin". It is never an absolute path.
	Path string
	// Reason states what disqualified it, in operator terms ("is not a
	// directory", "leads outside the tools folder"). It names no path.
	Reason string
}

// RootIntegrityError is the ErrRootIntegrity shape that names every
// offending root. Compare with errors.Is(err, ErrRootIntegrity) to
// classify the failure; recover it with errors.As to read the individual
// findings (a consumer that warns and runs tool-less needs the detail; a
// consumer that treats the class as fatal does not).
type RootIntegrityError struct {
	// Findings is every offending path with its reason, sorted by path
	// then reason so the same bad volume always reports identically.
	Findings []RootIntegrityFinding
}

func (e *RootIntegrityError) Error() string {
	return "managed root failed the integrity check: " + strings.Join(findingLines(e.Findings), "; ")
}

// Is makes errors.Is(err, ErrRootIntegrity) match.
func (*RootIntegrityError) Is(target error) bool { return target == ErrRootIntegrity }

// findingLines renders one "<path> <reason>" line per finding.
func findingLines(findings []RootIntegrityFinding) []string {
	lines := make([]string, 0, len(findings))
	for _, f := range findings {
		lines = append(lines, f.Path+" "+f.Reason)
	}
	return lines
}

// verifyRoots logs and returns a *RootIntegrityError naming every managed root
// that exists and is unfit; an absent one is not a finding, since New makes it.
func verifyRoots(log *slog.Logger, configDir, toolsDir string) error {
	// Cleaned, since Lstat follows a link that is written with a "/." behind it.
	found := inspectRoots(filepath.Clean(configDir), filepath.Clean(toolsDir))
	if len(found) == 0 {
		return nil
	}
	log.Error("tools.folder.refused", "detail", "The tools cannot start, because one of their folders is no folder, leads out of the tools folder or could not be looked at.",
		"finding_count", len(found), "findings", strings.Join(findingLines(found), "; "))
	return &RootIntegrityError{Findings: found}
}

// inspectRoots reports at most one finding per root, for one that is both as
// ToolsDir. The two may be symlinks: that is where the operator put them.
func inspectRoots(configDir, toolsDir string) []RootIntegrityFinding {
	var out []RootIntegrityFinding
	add := func(name, reason string) {
		if reason != "" {
			out = append(out, RootIntegrityFinding{Path: name, Reason: reason})
		}
	}
	if configDir != toolsDir {
		add("ConfigDir", inspectDir(configDir))
	}
	add("ToolsDir", inspectDir(toolsDir))
	// Containment is judged against the resolved ToolsDir: a volume may sit
	// behind a symlink, and every child would read as leading outside otherwise.
	// One that cannot be resolved contains nothing.
	resolved, _ := filepath.EvalSymlinks(toolsDir)
	for _, path := range managedDirs(toolsDir) {
		reason := inspectDir(path)
		if reason == "" {
			reason = inspectContainment(pathinside.Root(resolved), path)
		}
		add(managedName(pathinside.Root(toolsDir), path), reason)
	}
	slices.SortFunc(out, func(a, b RootIntegrityFinding) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// inspectDir says why path is no directory the engine can use, "" for one that
// is or that does not exist. A symlink that reaches nothing is a finding.
func inspectDir(path string) string {
	fi, err := os.Stat(path) // #nosec G703 -- a folder below the operator's own ToolsDir
	if errors.Is(err, fs.ErrNotExist) {
		if _, lerr := os.Lstat(path); errors.Is(lerr, fs.ErrNotExist) { // #nosec G703 -- as above
			return ""
		}
	}
	switch {
	case err != nil:
		return oserr.Failure("cannot be inspected", err).Error()
	case !fi.IsDir():
		return "is not a directory"
	}
	return ""
}

// inspectContainment says why path, an existing directory or nothing, leads
// out of the tools folder, "" when it does not.
func inspectContainment(toolsRoot pathinside.Root, path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ""
	case err != nil:
		return oserr.Failure("cannot be resolved", err).Error()
	case !toolsRoot.Contains(resolved):
		return "leads outside the tools folder"
	}
	return ""
}
