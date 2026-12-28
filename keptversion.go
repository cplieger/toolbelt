package toolbelt

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cplieger/toolbelt/v3/internal/retain"
)

// fallBack puts the newest kept version of name that passes its check back in
// use, after t could not be installed and the version in use, st's, does not
// work either. It returns that version, "" for none.
func (e *Engine) fallBack(ctx context.Context, name string, t *Tool, st *ToolStatus, output func(string)) string {
	kind := sourceKind(t.Source)
	if kind != SourceAqua && kind != SourceRelease || st.InstalledVersion == "" || e.probeInstalled(ctx, name, t, st) {
		return ""
	}
	for _, version := range e.inst.keptVersions(name) {
		if ctx.Err() != nil {
			return ""
		}
		if version == t.Version || version == st.InstalledVersion {
			continue
		}
		old := *t
		old.Version = version
		bins, err := e.useKept(ctx, name, &old)
		if err == nil {
			err = e.commitInstall(name, &old, &installOutcome{bins: bins})
		}
		if err != nil {
			e.log.Warn("toolbelt: a kept version does not work either", "tool", name, "version", version, "error", err)
			continue
		}
		e.inst.retireLinks(name, st.Bins, bins)
		output(fmt.Sprintf("%s %s, kept from before, is used meanwhile", name, version))
		return version
	}
	return ""
}

// useKept checks and links old's version from its folder, and returns its bins.
func (e *Engine) useKept(ctx context.Context, name string, old *Tool) ([]string, error) {
	spec := &InstallSpec{Files: releaseFiles(name, old.Release), SearchFiles: true}
	if sourceKind(old.Source) == SourceAqua {
		def := e.definition(name, old)
		if def == nil {
			return nil, fmt.Errorf("no aqua definition for %s", name)
		}
		var err error
		if spec, err = def.ResolveSpec(old.Version); err != nil {
			return nil, err
		}
	}
	e.inst.check = func(ctx context.Context, dir string, bins []string) error {
		return e.checkStaged(ctx, name, old, dir, bins)
	}
	return e.inst.linkKept(ctx, name, old.Version, spec)
}

// linkKept publishes the version in its folder as extractAndSwap and
// linkDeclaredBins publish a new one.
func (in *installer) linkKept(ctx context.Context, name, version string, spec *InstallSpec) ([]string, error) {
	tree := filepath.Join(in.optDir(), name, versionDirName(version))
	if singleFile(spec.Format) {
		spec = publishingAll(spec, artifactName(name, spec))
	}
	declared, err := in.resolveDeclaredFiles(tree, spec)
	if err != nil {
		return nil, err
	}
	for _, b := range declared {
		if err := in.claimBin(b.name); err != nil {
			return nil, b.file.fail("could not be linked", err)
		}
	}
	if err := in.checkStaged(ctx, tree, filepath.Join(filepath.Dir(tree), checkPrefix+rand.Text()), declared); err != nil {
		return nil, err
	}
	bins, err := in.linkDeclaredBins(tree, declared)
	if err == nil {
		// Pruning goes by when a version was last taken into use.
		now := time.Now()
		_ = os.Chtimes(tree, now, now)
	}
	return bins, err
}

// keptVersions are the versions of name with a folder of their own, the last one
// in use first.
func (in *installer) keptVersions(name string) []string {
	dirents, err := os.ReadDir(filepath.Join(in.optDir(), name))
	if err != nil {
		return nil
	}
	var entries []retain.Entry
	for _, d := range dirents {
		fi, err := d.Info()
		if err != nil || !d.IsDir() || strings.HasPrefix(d.Name(), ".") {
			continue
		}
		entries = append(entries, retain.Entry{Name: d.Name(), Activated: fi.ModTime()})
	}
	versions := make([]string, 0, len(entries))
	for _, entry := range retain.Order(entries) {
		if v, err := url.PathUnescape(entry.Name); err == nil && versionDirName(v) == entry.Name {
			versions = append(versions, v)
		}
	}
	return versions
}
