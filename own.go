package toolbelt

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// The app's own tools (Config.Own) are programs it cannot do without, at a
// version it was built for. They stand in no file, so nobody else changes them,
// and a tools.json that cannot be read does not concern them.

// Installed is a tool that works.
type Installed struct {
	Version string
	// Path is the program's absolute path in the folder of its version, which
	// stays there while a later version is installed beside it.
	Path string
}

// checked validates cfg and returns the tools the app fixes.
func (cfg *Config) checked() (map[string]CatalogEntry, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return ownTools(cfg.Own)
}

// ownTools is a copy of own that the engine keeps, with what every such entry
// must state checked.
func ownTools(own map[string]CatalogEntry) (map[string]CatalogEntry, error) {
	out := make(map[string]CatalogEntry, len(own))
	for _, name := range slices.Sorted(maps.Keys(own)) {
		ce := own[name]
		if err := fixOwn(name, &ce); err != nil {
			return nil, fmt.Errorf("toolbelt: Own[%q]: %w", name, err)
		}
		out[name] = ce
	}
	return out, nil
}

func fixOwn(name string, ce *CatalogEntry) error {
	switch {
	case !validToolName(name):
		return errors.New("a name must be " + toolNameRule)
	case sourceKind(ce.Source) != SourceAqua || ce.Aqua == nil:
		return errors.New("it needs an aqua: source and the definition of its download")
	case ce.Version == "":
		return errors.New("it needs a version")
	case len(ce.Requires) > 0:
		return errors.New("it cannot require another tool")
	}
	digest, ok := strings.CutPrefix(ce.Digests[runtime.GOARCH], algSHA256+":")
	if raw, err := hex.DecodeString(digest); !ok || err != nil || len(raw) != 32 {
		return fmt.Errorf("it needs the digest of its download for %s, as sha256: and 64 hex digits", runtime.GOARCH)
	}
	def := *ce.Aqua
	def.digest = strings.ToLower(digest)
	if _, err := def.ResolveSpec(ce.Version); err != nil {
		return err
	}
	ce.Name, ce.Aqua, ce.Essential, ce.VersionArgs = name, &def, true, slices.Clone(ce.VersionArgs)
	return nil
}

// ownRow is name's row when the app fixes it.
func (e *Engine) ownRow(name string) (*Tool, bool) {
	ce, ok := e.own[name]
	if !ok {
		return nil, false
	}
	return &Tool{Source: ce.Source, Version: ce.Version, Description: ce.Description, Probe: ce.Probe, VersionArgs: ce.VersionArgs}, true
}

// anyRow is name's row, the app's own or the list's.
func (e *Engine) anyRow(name string) (*Tool, error) {
	if t, own := e.ownRow(name); own {
		return t, nil
	}
	m, err := e.store.LoadManifest()
	if err != nil {
		return nil, err
	}
	t, ok := m.Tools[name]
	if !ok {
		return nil, ErrNotFound
	}
	return &t, nil
}

// refuseOwn is the refusal of a change to a tool the app fixes.
func (e *Engine) refuseOwn(name string) error {
	if _, own := e.own[name]; own {
		return &EssentialError{Tool: name}
	}
	return nil
}

// definition is the aqua definition name's row installs by.
func (e *Engine) definition(name string, t *Tool) *AquaPackage {
	if ce, own := e.own[name]; own {
		return ce.Aqua
	}
	return e.aquaDef(t.Source)
}

func (e *Engine) ensureOwn(ctx context.Context, name string, t *Tool) error {
	done, err := e.admit()
	if err != nil {
		return err
	}
	_, present, err := e.alreadyInstalled(ctx, name, t)
	done()
	if err != nil || present {
		return err
	}
	job, err := e.queue.Enqueue(JobKindInstall, []string{name})
	if err != nil {
		return err
	}
	return e.waitInstalled(ctx, name, job)
}

func (e *Engine) installOwn(ctx context.Context, j *job, name string, t *Tool, output func(string)) error {
	e.queue.setCovers(j, []string{name})
	err := e.installRow(ctx, name, t, output)
	if err == nil {
		return nil
	}
	output(fmt.Sprintf("ERROR %s: %v", name, err))
	return fmt.Errorf("%s: %w", name, err)
}

// Installed is the version of name that works now, and false when none does. It
// asks the same check as Inventory, changes nothing, and answers while a job runs.
// The version can be another than the one that is wanted: an install that failed
// leaves the one before it in use.
func (e *Engine) Installed(ctx context.Context, name string) (Installed, bool, error) {
	done, err := e.admit()
	if err != nil {
		return Installed{}, false, err
	}
	defer done()
	t, err := e.anyRow(name)
	if err != nil {
		return Installed{}, false, err
	}
	state, err := e.store.State()
	if err != nil {
		return Installed{}, false, err
	}
	st := state.Tools[name]
	if st.InstalledVersion == "" || t.Disabled || !e.probeInstalled(ctx, name, t, &st) {
		return Installed{}, false, ctx.Err()
	}
	if sourceKind(t.Source) == SourceApt {
		return Installed{Version: st.InstalledVersion}, true, nil
	}
	path, err := filepath.EvalSymlinks(filepath.Join(e.binDir(), probeBin(name, t, recordedBins(name, t, &st))))
	if err != nil {
		return Installed{}, false, oserr.Failure("locate the program", err)
	}
	return Installed{Version: st.InstalledVersion, Path: path}, true, nil
}
