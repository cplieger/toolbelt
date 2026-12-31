package toolbelt

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/toolbelt/v3/internal/retain"
)

// keptVersions are the versions of name with a folder of their own, the one used
// last first.
func (in *installer) keptVersions(name string) []string {
	dirents, err := os.ReadDir(filepath.Join(in.optDir(), name))
	if err != nil {
		return nil
	}
	var entries []retain.Entry
	for _, d := range dirents {
		if fi, err := d.Info(); err == nil && d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
			entries = append(entries, retain.Entry{Name: d.Name(), Activated: fi.ModTime()})
		}
	}
	versions := make([]string, 0, len(entries))
	for _, entry := range retain.Order(entries) {
		if v, err := url.PathUnescape(entry.Name); err == nil && versionDirName(v) == entry.Name {
			versions = append(versions, v)
		}
	}
	return versions
}

// markUsed makes tree the folder of its tool that was used last. A failure costs
// only which older version is kept.
func markUsed(tree string) {
	now := time.Now()
	_ = os.Chtimes(tree, now, now)
}

// fallBack puts the version of name on disk that was used last and passes its
// check into use, after t could not be installed and the version in use, st's, does
// not run either. That can be st's own, when only its link was at fault. It
// returns that version, "" for none. Every folder is of st's source: an install
// from another one removes them (installRow).
func (e *Engine) fallBack(ctx context.Context, name string, t *Tool, st *ToolStatus, output func(string)) string {
	if !e.canFallBack(ctx, name, t, st) {
		return ""
	}
	for _, version := range e.inst.keptVersions(name) {
		if ctx.Err() != nil {
			return ""
		}
		old := *t
		old.Version = version
		bins, err := e.useKept(ctx, name, &old)
		if err == nil {
			// Of an older version nobody noted how it was verified.
			res := installOutcome{bins: bins, checksum: checksumUnverified, kept: true}
			if version == st.InstalledVersion {
				res.checksum = st.Checksum
			}
			err = e.commitInstall(name, &old, &res)
		}
		if err != nil {
			e.log.Warn("tools.kept_version.unusable", "detail", "A version that was kept from before could not be put to use either.", "tool", name, "version", version, "reason", err)
			continue
		}
		e.inst.retireLinks(name, st.Bins, bins)
		output(fmt.Sprintf("%s %s, kept from before, is used meanwhile", name, version))
		return version
	}
	return ""
}

// canFallBack reports whether the version in use, st's, does not run, and a version
// on disk could tell by its own command that it does.
func (e *Engine) canFallBack(ctx context.Context, name string, t *Tool, st *ToolStatus) bool {
	kind, bins := sourceKind(t.Source), recordedBins(name, t, st)
	if kind != SourceAqua && kind != SourceRelease || st.InstalledVersion == "" || !st.sameSource(t) || !slices.Contains(bins, probeBin(name, t, bins)) {
		return false
	}
	v := e.probeTool(ctx, name, t, st)
	// A busy machine is no reason to go back.
	return !v.OK && !v.unsure
}

// useKept checks old's version in its folder, links it and returns its bins.
func (e *Engine) useKept(ctx context.Context, name string, old *Tool) ([]string, error) {
	spec := &InstallSpec{Files: releaseFiles(name, old.Release), SearchFiles: true}
	if sourceKind(old.Source) == SourceAqua {
		def := e.aquaDef(old.Source)
		if def == nil {
			return nil, fmt.Errorf("no aqua definition for %s", name)
		}
		var err error
		if spec, err = def.ResolveSpec(old.Version); err != nil {
			return nil, err
		}
	}
	tree := e.inst.versionDir(name, old.Version)
	declared, err := e.inst.declaredIn(tree, name, spec)
	if err != nil {
		return nil, err
	}
	if err := e.inst.claimAll(declared); err != nil {
		return nil, err
	}
	e.inst.check = func(ctx context.Context, dir string, bins []string) error {
		return e.checkStaged(ctx, name, old, dir, bins)
	}
	if err := e.inst.checkStaged(ctx, tree, filepath.Join(filepath.Dir(tree), checkPrefix+rand.Text()), declared); err != nil {
		return nil, err
	}
	markUsed(tree)
	return e.inst.linkDeclaredBins(tree, declared)
}
