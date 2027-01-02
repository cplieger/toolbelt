package toolbelt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/toolbelt/v3/internal/errtext"
	"github.com/cplieger/toolbelt/v3/internal/verdict"
)

// Sentinel errors. Compare with errors.Is; *DependentsError additionally
// carries the dependent names, *EssentialError the essential tool and
// *RootIntegrityError the offending roots (errors.As).
var (
	// ErrConfig marks a New or a SetRefresh refused for a value the app itself got wrong.
	ErrConfig = errors.New("toolbelt: invalid config")
	// ErrNotFound marks an operation on a tool the manifest doesn't have.
	ErrNotFound = errors.New("toolbelt: tool not found")
	// ErrExists marks an Add of a name the manifest already holds.
	ErrExists = errors.New("toolbelt: tool already exists")
	// ErrHasDependents marks a refused remove/disable: enabled entries
	// still require the tool (directly or as an implied backend).
	ErrHasDependents = errors.New("toolbelt: tool has dependents")
	// ErrEssential marks a refused remove: the consumer's bundled-tools
	// file declares this tool necessary (CatalogEntry.Essential).
	// Disabling it is still allowed — see that field for why only deletion
	// is refused.
	ErrEssential = errors.New("toolbelt: tool is essential to this application")
	// ErrDisabled marks an install attempt on a disabled template.
	// Enabling is an explicit state change (Patch Disabled=false), never
	// a side effect of a retry.
	ErrDisabled = errors.New("toolbelt: tool is disabled")
	// ErrUnknownJob marks a Wait on a job id the queue does not know:
	// never enqueued, or the job ended before the Wait began and its
	// result has since been dropped from the retained history.
	ErrUnknownJob = errors.New("toolbelt: unknown job")
	// ErrRootIntegrity marks a New refused because a managed root is not a
	// directory, cannot be inspected or, beneath ToolsDir, leads outside it.
	// *RootIntegrityError names each one.
	ErrRootIntegrity = errors.New("toolbelt: managed root failed the integrity check")
	// ErrQueueFull marks a job refused because 8 jobs other than a queued
	// reconcile or check-servers job already wait. Transient: the request may be retried, and a
	// refused Add, Patch or Remove has not written the manifest.
	ErrQueueFull = errors.New("toolbelt: too many queued tool jobs")
	// ErrShuttingDown marks a job refused, or a probe cut short, because
	// Shutdown has begun.
	ErrShuttingDown = errors.New("toolbelt: engine shutting down")
	// ErrDpkgInterrupted marks an apt job apt-get refused because an earlier
	// dpkg run was interrupted. The engine never repairs dpkg: an operator
	// runs dpkg --configure -a where the engine runs, then retries the job.
	// Job.ErrorCode is ErrorCodeDpkgInterrupted.
	ErrDpkgInterrupted = errors.New("toolbelt: dpkg was interrupted: an operator must run dpkg --configure -a")
	// ErrStateUnreadable marks an operation refused because tools-state.json,
	// the record of what the engine installed, exists but cannot be read or
	// decoded. The file is left as it is, so the refusal lasts until an
	// operator repairs or deletes it; deleting it forgets every install.
	ErrStateUnreadable = errors.New("toolbelt: install state unreadable")
)

// EssentialError is the ErrEssential shape. Tool is the tool a removal or a
// manifest replacement would drop; Dependent, when set, is the essential tool
// that requires it, which the cascade would remove, and when empty Tool itself
// is essential.
type EssentialError struct {
	Tool      string
	Dependent string
}

func (e *EssentialError) Error() string {
	if e.Dependent != "" {
		return fmt.Sprintf("%v: %s, which needs %s", ErrEssential, e.Dependent, e.Tool)
	}
	return fmt.Sprintf("%v: %s", ErrEssential, e.Tool)
}

// Is makes errors.Is(err, ErrEssential) match.
func (*EssentialError) Is(target error) bool { return target == ErrEssential }

// DependentsError is the ErrHasDependents shape that names the enabled
// entries blocking a remove/disable, directly or through another entry.
type DependentsError struct {
	Dependents []string
}

func (e *DependentsError) Error() string {
	return fmt.Sprintf("tool has dependents: %s", strings.Join(e.Dependents, ", "))
}

// Is makes errors.Is(err, ErrHasDependents) match.
func (*DependentsError) Is(target error) bool { return target == ErrHasDependents }

// defaultBackends maps a source kind to the tool that must be installed
// first for the backend to function at all.
//
// It is the FALLBACK, not the authority: the answer belongs to the
// catalog (Catalog.Backends), because which entry provides npm is a fact
// about the catalog's contents while knowing how to run npm is the
// engine's. This copy exists so a catalog compiled before that field
// existed, or one that names only some kinds, still resolves a backend.
var defaultBackends = map[string]string{
	SourceNpm:   "node",
	SourcePip:   "uv",
	SourceCargo: "rust",
	SourceGo:    "go",
}

// backendFor names the tool a source kind needs installed first, the
// catalog's answer taking precedence over defaultBackends per KIND rather
// than wholesale — a catalog that names one kind must not silently drop
// the rest.
func backendFor(backends map[string]string, kind string) (string, bool) {
	if d, ok := backends[kind]; ok {
		// An empty value is how a catalog says this kind needs no backend
		// at all, which a missing key cannot express while a default
		// exists.
		return d, d != ""
	}
	d, ok := defaultBackends[kind]
	return d, ok
}

// backendsLast orders an uninstall sequence so a name that is the backend of
// another name's source kind runs after it: removing node takes bin/npm,
// which the npm tools' own uninstall still runs.
func backendsLast(names []string, sourceOf func(string) string, backends map[string]string) []string {
	providers := map[string]bool{}
	for _, n := range names {
		if b, ok := backendFor(backends, sourceKind(sourceOf(n))); ok && b != n {
			providers[b] = true
		}
	}
	out := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return providers[n] })
	for _, n := range names {
		if providers[n] {
			out = append(out, n)
		}
	}
	return out
}

// DefaultBackends returns the source-kind-to-backend-tool map a compiled
// catalog should carry: npm needs node, pip needs uv, cargo needs rust,
// go needs go. Exported for the catalog compiler, which stamps it into
// every artifact, so a consumer with another backend edits its own
// bundled-tools file rather than a Go map. Returns a fresh copy each call.
func DefaultBackends() map[string]string {
	return maps.Clone(defaultBackends)
}

// --- read side ---

// Inventory assembles the full read-side snapshot: every manifest entry
// joined with install state, the system group, and the active job. Once
// Shutdown has begun it returns an error matching ErrShuttingDown without
// reading anything, and a call under way that finds Shutdown begun when its
// reads end returns that error rather than rows, since a check Shutdown cut
// short would read as not installed.
func (e *Engine) Inventory() (*Inventory, error) {
	done, err := e.admit()
	if err != nil {
		return nil, fmt.Errorf("inventory: %w", err)
	}
	defer done()
	ctx := context.Background()
	m, err := e.store.LoadManifest()
	if err != nil {
		return nil, err
	}
	st, err := e.store.State()
	if err != nil {
		return nil, err
	}
	installing := e.queue.InstallingSet()

	res := &Inventory{Tools: []ToolInfo{}, System: e.systemTools(), Own: e.ownInventory(ctx), Job: e.queue.Active()}
	// Discovered packages exclude anything the manifest holds, whatever its
	// source: a name in Tools is already rendered there, and a package that
	// appeared in both groups would offer a delete control in one and not the
	// other for the same thing.
	res.AptPackages = e.discoveredApt(ctx, m)
	dependents := dependentsIndex(m, e.cat())
	names := make([]string, 0, len(m.Tools))
	for n := range m.Tools {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		t := m.Tools[n]
		s := st.Tools[n]
		res.Tools = append(res.Tools, e.toolInfo(ctx, n, &t, &s, m.releaseAge(), installing[n], enabledDependents(m, dependents, n)))
	}
	if e.shuttingDown() {
		return nil, fmt.Errorf("inventory: %w", ErrShuttingDown)
	}
	return res, nil
}

// toolInfo builds one inventory row. age is Manifest.releaseAge.
func (e *Engine) toolInfo(ctx context.Context, name string, t *Tool, s *ToolStatus, age time.Duration, installing bool, dependents []string) ToolInfo {
	v := ToolInfo{
		Name:             name,
		Source:           t.Source,
		Version:          t.Version,
		Pin:              t.Pin,
		AllowScripts:     t.AllowScripts,
		Disabled:         t.Disabled,
		Requires:         t.Requires,
		Dependents:       dependents,
		Description:      t.Description,
		Origin:           t.Origin,
		Installed:        e.installedFor(ctx, name, t, s),
		InstalledVersion: s.InstalledVersion,
		Installing:       installing,
		LastError:        textsafe.SanitizeSingleLine(s.LastError),
		SkippedScripts:   s.SkippedScripts,
	}
	if cat, ok := e.cat().Lookup(name); ok {
		v.Lsp = cat.Lsp
		v.Essential = cat.Essential
	}
	// The checksum answer describes an artifact that is present, so it
	// travels only with an installed row: a status surviving a wiped
	// volume would otherwise report "verified" about a binary that is
	// gone.
	if v.Installed {
		v.Checksum = s.Checksum
		v.Provenance = s.provenance()
		v.ServerError = e.servers.get(name).why
		v.Commands = e.rowCommands(t, s)
		v.InstalledAt = unixMilli(s.InstalledAt)
		v.UpdatedAt = unixMilli(s.UpdatedAt)
	}
	aq := e.aquaDef(t.Source)
	d := e.versions.Cached(t, aq)
	v.Prereleases = d.takesPrereleases(t, aq)
	latest := e.cat().heldVersion(name, t)
	if latest == "" {
		if d.age < age {
			// The wait is longer now than when it was asked.
			d = decision{}
		}
		latest = d.take
		if !t.Pin && !t.Disabled {
			v.IncompleteVersion = d.passed.version
		}
		if d.waiting != "" && d.waiting != t.Version && !t.Pin && !t.Disabled {
			// The number of days may have changed since.
			if until := d.since.Add(age); time.Now().Before(until) {
				v.WaitingVersion, v.WaitingUntil = d.waiting, unixMilli(until)
			} else {
				latest = d.waiting
			}
		}
	} else if cat, ok := e.cat().Lookup(name); ok {
		// The app's own words say why it is held; a row keeps those it was added with.
		v.Description = cmp.Or(cat.Description, v.Description)
	}
	if latest != t.Version && s.refusedUntil(t, latest, time.Now()).IsZero() {
		v.Latest = latest
	}
	return v
}

// unixMilli is t in Unix milliseconds, 0 for the zero time.
func unixMilli(t time.Time) UnixMillis {
	if t.IsZero() {
		return 0
	}
	return UnixMillis(t.UnixMilli())
}

// rowCommands is ToolInfo.Commands for an installed row.
func (e *Engine) rowCommands(t *Tool, s *ToolStatus) []string {
	if pkg, ok := strings.CutPrefix(t.Source, SourceApt+":"); ok {
		if e.aptSeen == nil {
			return aptCommands(pkg)
		}
		return slices.Clone(e.aptSeen.commands(pkg))
	}
	cmds := slices.Concat(s.Bins, s.PMBins)
	slices.Sort(cmds)
	return slices.Compact(cmds)
}

// installedFor is the row-level installed flag. Enabled entries use the
// probe (recorded bins, falling back to the derived probe name so
// pre-seeded volumes read as installed); disabled templates count as
// installed only while the engine still owns a footprint (an unmanaged
// same-name binary must not make a template look installed).
func (e *Engine) installedFor(ctx context.Context, name string, t *Tool, s *ToolStatus) bool {
	if t.Disabled {
		return s.owned()
	}
	return e.probeInstalled(ctx, name, t, s)
}

// probeInstalled lives in probe.go: presence plus a bounded execution
// of the tool, and a version match when the definition declares one.

func (e *Engine) systemTools() []SystemTool {
	out := make([]SystemTool, 0, len(e.system))
	for _, b := range e.system {
		out = append(out, SystemTool{Name: b, Installed: hasSystemBin(b)})
	}
	return out
}

// SearchCounts is one query answered from every corpus the engine
// searches, each block cut to its cap beside the count it had before
// the cut. A block is cut iff its Matched count exceeds its length;
// nothing else reports a cut.
//
// The catalog entries alias the catalog: do not mutate their slice fields
// (see [CatalogEntry]).
type SearchCounts struct {
	// AptState says WHY the package list did or did not answer; see
	// [AptState]. AptAvailable is the same verdict narrowed to a bool.
	// The two strings lead the struct because govet's fieldalignment
	// wants them ahead of the slices.
	AptState AptState
	// AptReason is [AptUnavailableReason] when AptState is
	// [AptStateUnavailable], else empty.
	AptReason string
	// Installable is the catalog entries with an install source, minus
	// those already in the manifest (empty query = featured set).
	Installable []CatalogEntry
	// Unavailable is the catalog entries no install source exists for (see
	// [Catalog.Unavailable]), filtered like Installable so a name the user
	// already has by some other route is not offered as uninstallable.
	Unavailable []CatalogEntry
	// Apt ranks the Debian packages; empty when AptAvailable is false.
	Apt []AptHit
	// AptUnavailable ranks the packages apt would offer from the list
	// already on disk, where apt cannot install them: the Apt block's
	// counterpart to Unavailable. Empty when no package list is on disk or
	// nothing in it matches.
	AptUnavailable []AptHit
	// InstallableMatched is how many entries Installable would hold had
	// nothing cut it.
	InstallableMatched int
	// UnavailableMatched is how many entries Unavailable would hold had
	// nothing cut it.
	UnavailableMatched int
	// AptUnavailableMatched is how many packages AptUnavailable would hold
	// had nothing cut it.
	AptUnavailableMatched int
	// AptMatched is how many packages Apt would hold had nothing cut it.
	AptMatched int
	// AptAvailable is AptState narrowed to a bool: false means
	// the package list could not be consulted, which a consumer must
	// render differently from an empty Apt.
	AptAvailable bool
}

// SearchWithCounts answers one query from every corpus at once. It never
// waits on the network: the first search starts the package index's refresh
// and answers from what is loaded, nothing on a cold engine; where apt cannot
// install, it waits for the one read of the list on disk. Once Shutdown has
// begun it returns an error matching ErrShuttingDown, its only error, without
// reading anything; Shutdown waits for a search under way.
func (e *Engine) SearchWithCounts(query string) (SearchCounts, error) {
	done, err := e.admit()
	if err != nil {
		return SearchCounts{}, fmt.Errorf("search: %w", err)
	}
	defer done()
	var sc SearchCounts
	sc.Installable, sc.InstallableMatched = e.searchInstallable(query)
	sc.Unavailable, sc.UnavailableMatched = e.searchUnavailable(query)
	sc.Apt, sc.AptMatched, sc.AptState = e.searchApt(query)
	sc.AptAvailable = sc.AptState == AptStateAvailable
	if sc.AptState == AptStateUnavailable {
		sc.AptReason = AptUnavailableReason()
		sc.AptUnavailable, sc.AptUnavailableMatched = e.searchAptUnavailable(query)
	}
	return sc, nil
}

func (e *Engine) searchInstallable(query string) (hits []CatalogEntry, matched int) {
	return cutSearch(e.filterInstalled(e.cat().Search(query)))
}

func (e *Engine) searchUnavailable(query string) (hits []CatalogEntry, matched int) {
	return cutSearch(e.filterInstalled(e.cat().SearchUnavailable(query)))
}

// cutSearch caps a filtered block at searchLimit and reports how many
// rows it held before the cap. It runs AFTER filterInstalled so the count
// and the rows describe one population: a cut taken before the filter
// would count a row the filter then drops, and report a cut on a reply
// that carries every row the user can see.
func cutSearch(hits []CatalogEntry) (cut []CatalogEntry, matched int) {
	matched = len(hits)
	return hits[:min(matched, searchLimit)], matched
}

// filterInstalled drops hits already present in the manifest. An
// unreadable manifest returns the hits unfiltered rather than nothing: a
// search that silently goes empty is worse than one that offers a tool
// the user already has, and the Add path refuses a duplicate anyway.
//
// It filters in place over the caller's slice, which aliases nothing the
// catalog owns because Catalog.Search allocated it.
func (e *Engine) filterInstalled(hits []CatalogEntry) []CatalogEntry {
	if len(hits) == 0 {
		return hits
	}
	m, err := e.store.LoadManifest()
	if err != nil {
		e.log.Warn("tools.search.not_filtered", "detail", "tools.json cannot be read, so a search also shows tools that are already in it.", "reason", slogx.Reason(err))
		return hits
	}
	out := hits[:0]
	for i := range hits {
		if _, exists := m.Tools[hits[i].Name]; !exists {
			out = append(out, hits[i])
		}
	}
	return out
}

// AptState says what one search could learn from the Debian package
// corpus. It splits the false half of [SearchCounts].AptAvailable,
// which covers two facts that mean opposite things to a reader:
// a host where apt cannot be used at all, and a host whose index has not
// been read yet.
//
// The zero value states nothing, so a consumer decoding a reply from an
// engine that predates this falls back to the bool.
type AptState string

// The states, ordered by how much the corpus can ever say. There is no
// name for the zero value: no search that answers returns it, and it exists
// on the wire only as the absence a consumer reads from an older engine.
const (
	// AptStateUnavailable means apt cannot install here (see
	// [AptUnavailableReason]), so no search offers an installable package.
	AptStateUnavailable AptState = "unavailable"
	// AptStateIndexing means apt is usable and no package index is
	// loaded. The first search starts the load and answers without it, so
	// a later search answers from the corpus — a consumer says it is
	// checking rather than asserting an absence it cannot support.
	AptStateIndexing AptState = "indexing"
	// AptStateAvailable means the corpus answered this query, so an empty
	// Apt block means nothing matched.
	AptStateAvailable AptState = "available"
)

func (e *Engine) searchApt(query string) (hits []AptHit, matched int, state AptState) {
	if !AptAvailable() {
		return nil, 0, AptStateUnavailable
	}
	if e.aptIdx.stale() {
		e.aptIdx.refresh(e.life)
	}
	hits, matched, consulted := e.aptIdx.Search(query)
	if !consulted {
		return nil, 0, AptStateIndexing
	}
	return e.aptHitsWithCandidate(hits), matched, AptStateAvailable
}

// searchAptUnavailable ranks the list on disk without the candidate lookup
// the Apt block pays for: no install will take one. It waits for the one
// disk read, a local apt-cache run (refresh never runs apt-get update here),
// so even the first reply carries the hits.
func (e *Engine) searchAptUnavailable(query string) (hits []AptHit, matched int) {
	if e.aptIdx.stale() {
		e.aptIdx.refresh(e.life)
		e.aptIdx.refreshing.Wait()
	}
	hits, matched, _ = e.aptIdx.Search(query)
	return hits, matched
}

// aptHitsWithCandidate fills in the version apt would install for the
// capped result set only: it costs one apt-cache run per package, cheap
// for a search's eight hits and absurd for the whole index. A package
// whose candidate cannot be read keeps an empty version rather than
// dropping out of the results.
func (e *Engine) aptHitsWithCandidate(hits []AptHit) []AptHit {
	if len(hits) == 0 {
		return hits
	}
	ctx, release := e.bound(context.Background(), aptCandidateBudget)
	defer release()
	for i := range hits {
		// Validated with the same grammar the install path applies, so
		// the two readers of one apt-cache candidate cannot disagree
		// about whether it is a version. They did: search displayed
		// openssh-client's epoch candidate that Add then refused.
		if v, err := e.inst.aptCandidate(ctx, hits[i].Name); err == nil && validVersion(SourceApt, v) {
			hits[i].Candidate = v
		}
	}
	return hits
}

// aptCandidateBudget bounds the whole candidate-resolution pass over one
// capped result set. apt-cache is a local index read, so this is a
// runaway guard rather than a working budget.
const aptCandidateBudget = 10 * time.Second

// Jobs returns the active job, the jobs that wait behind it in the order they will
// run, and the ended ones, newest first. Those that have run have their output tail.
func (e *Engine) Jobs() (active *Job, waiting, recent []*Job) { return e.queue.Snapshot() }

// CancelJob aborts a queued or running job. The cancellation is
// attributed to the caller: the job's CancelCause reports CancelCaller,
// distinguishing a deliberate cancel (this call, including the httpapi
// cancel route) from the CancelShutdown cancellations Shutdown produces,
// unless Shutdown or the timeout reached the running job first.
func (e *Engine) CancelJob(id string) bool { return e.queue.Cancel(id) }

// Wait blocks until the job reaches a terminal state and returns its
// final view, a copy of its own for each caller, or ctx.Err() when ctx
// ends first; a job that has already
// ended is returned even when ctx is done. A Wait in progress always
// receives its job's result, however many jobs finish meanwhile.
func (e *Engine) Wait(ctx context.Context, jobID string) (*Job, error) {
	return e.queue.Wait(ctx, jobID)
}

// --- write side ---

// AddRequest is the Add call's body: intent for a new tool. Every field
// except Name is optional when the catalog knows the name.
type AddRequest struct {
	Name        string   `json:"name"`
	Source      string   `json:"source,omitempty"`  // optional when the catalog knows the name
	Version     string   `json:"version,omitempty"` // optional: resolve latest
	Description string   `json:"description,omitempty"`
	Origin      string   `json:"origin,omitempty"`
	Install     string   `json:"install,omitempty"`
	Uninstall   string   `json:"uninstall,omitempty"`
	Probe       string   `json:"probe,omitempty"`
	Python      string   `json:"python,omitempty"` // pip: only; see Tool.Python
	Requires    []string `json:"requires,omitempty"`
	// VersionArgs sets Tool.VersionArgs; empty takes the catalog's.
	VersionArgs []string `json:"version_args,omitempty"`
	Pin         bool     `json:"pin,omitempty"`
	// AllowScripts sets Tool.AllowScripts.
	AllowScripts bool `json:"allow_scripts,omitempty"`
	// Prereleases sets Tool.Prereleases.
	Prereleases *bool `json:"prereleases,omitempty"`
	// Disabled adds the entry as a template: recorded, not installed,
	// no job enqueued (Add then returns a nil Job).
	Disabled bool `json:"disabled,omitempty"`
}

// Add records a new tool in the manifest and, unless the request marks
// it disabled, enqueues its install. Present-and-enabled is the default
// intent: adding means "have this installed". Its latest-version lookup, for
// a request with no version, ends with ctx, not with Shutdown.
func (e *Engine) Add(ctx context.Context, req *AddRequest) (*Job, error) {
	name := strings.TrimSpace(req.Name)
	if !validToolName(name) {
		return nil, errors.New("invalid tool name: a name must be " + toolNameRule)
	}
	// Checked before resolution, so a known name never costs a lookup or
	// answers with its failure; the locked check below covers a racing Add.
	// Released before the lookup, which ends with ctx rather than Shutdown.
	release, err := e.admit()
	if err != nil {
		return nil, err
	}
	m, err := e.store.LoadManifest()
	release()
	if err != nil {
		return nil, err
	}
	if _, exists := m.Tools[name]; exists {
		return nil, fmt.Errorf("%w: %s", ErrExists, name)
	}
	t, err := e.resolveNewTool(ctx, name, req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	done, err := e.admit()
	if err != nil {
		return nil, err
	}
	defer done()
	var res reservation
	err = e.store.MutateManifest(func(m *Manifest) error {
		if _, exists := m.Tools[name]; exists {
			return fmt.Errorf("%w: %s", ErrExists, name)
		}
		m.Tools[name] = t
		if t.Disabled {
			return nil
		}
		var rerr error
		res, rerr = e.queue.reserve(JobKindInstall, []string{name}, nil)
		return rerr
	})
	return e.commitJob(res, err)
}

// commitJob ends the transaction Add, Patch and remove share: the job is
// reserved inside the manifest mutation, so a refusal aborts the write and
// no rollback can clobber a concurrent edit, and it is published only after
// the write, so the worker never runs it against the old manifest.
func (e *Engine) commitJob(res reservation, err error) (*Job, error) {
	if err != nil {
		e.queue.release(res)
		return nil, err
	}
	if res == "" {
		return nil, nil
	}
	return e.queue.publish(res), nil
}

// resolveNewTool merges the request with catalog knowledge and, for
// enabled adds, resolves a concrete version. Disabled templates stay
// fully offline (their version hydrates at enable time). Its errors do
// not name the tool: Add and the dependency path each name it once.
func (e *Engine) resolveNewTool(ctx context.Context, name string, req *AddRequest) (Tool, error) {
	t := Tool{
		Source:       strings.TrimSpace(req.Source),
		Version:      strings.TrimSpace(req.Version),
		Pin:          req.Pin,
		AllowScripts: req.AllowScripts,
		Prereleases:  req.Prereleases,
		Disabled:     req.Disabled,
		Requires:     req.Requires,
		Description:  strings.TrimSpace(req.Description),
		Origin:       req.Origin,
		Install:      strings.TrimSpace(req.Install),
		Uninstall:    strings.TrimSpace(req.Uninstall),
		Probe:        strings.TrimSpace(req.Probe),
		Python:       strings.TrimSpace(req.Python),
	}
	if len(req.VersionArgs) > 0 {
		t.VersionArgs = req.VersionArgs
	}
	if cat, ok := e.cat().Lookup(name); ok {
		mergeCatalogDefaults(&t, &cat)
	}
	if err := validatePython(t.Source, t.Python); err != nil {
		return t, err
	}
	if err := validateAllowScripts(&t); err != nil {
		return t, err
	}
	if err := validatePrereleases(&t); err != nil {
		return t, err
	}
	if err := validateArgs("version_args", t.VersionArgs); err != nil {
		return t, err
	}
	if err := validateRequires(t.Requires); err != nil {
		return t, err
	}
	if t.Disabled {
		// Template: no source requirement, no network. Hydration
		// completes it when it is enabled.
		err := validateTemplate(&t)
		return t, err
	}
	if t.Source == "" {
		return t, e.noSourceError(name)
	}
	if err := validateSource(t.Source, t.Install); err != nil {
		return t, err
	}
	if t.Version == "" {
		version, err := e.firstVersion(ctx, name, &t)
		if err != nil {
			return t, err
		}
		t.Version = version
	}
	if !validVersion(t.Source, t.Version) {
		return t, versionRejected(t.Source)
	}
	return t, nil
}

// noSourceError explains an add for which neither the caller nor the
// catalog supplied a source. The catalog may know the tool and have no
// way to install it (mise core:/vfox:/conda: backends), where "unknown
// tool" would send the user looking for a typo, so it names the reason.
// It is asked only when the catalog was the only knowledge, so a
// hand-authored manual entry for one of these names keeps working.
func (e *Engine) noSourceError(name string) error {
	u, ok := e.cat().Unavailable[name]
	switch {
	case !ok:
		return errors.New("unknown tool: pick a source from npm:, pip:, cargo:, go:, aqua: or manual")
	case u.Reason != "":
		return fmt.Errorf("no install source in the catalog, which gives the reason %q. Install it in a shell, or add it with an explicit source",
			textsafe.SanitizeSingleLine(u.Reason))
	default:
		return errors.New("no install source in the catalog. Install it in a shell, or add it with an explicit source")
	}
}

// mergeCatalogDefaults fills unset fields of t from the catalog entry.
// Fields other than the source are inherited only when the sources
// agree, so a user's explicit source override never pulls in a
// mismatched definition.
func mergeCatalogDefaults(t *Tool, cat *CatalogEntry) {
	if t.Source == "" {
		t.Source = cat.Source
	}
	if t.Source != cat.Source {
		return
	}
	if t.Description == "" {
		t.Description = cat.Description
	}
	// The slices share the catalog's backing arrays (CatalogEntry's doc):
	// a merged row is only read, then marshalled into tools.json.
	if t.Requires == nil {
		t.Requires = cat.Requires
	}
	if t.VersionArgs == nil {
		t.VersionArgs = cat.VersionArgs
	}
	if t.Install == "" {
		t.Install = cat.Install
	}
	if t.Uninstall == "" {
		t.Uninstall = cat.Uninstall
	}
	if t.Probe == "" {
		t.Probe = cat.Probe
	}
	if t.Version == "" {
		t.Version = cat.Version
	}
	if t.Release == nil {
		t.Release = cat.Release
	}
}

// PatchRequest edits an existing tool. Pointer fields distinguish
// "absent" from zero values. Disabled is the enable/disable toggle:
// false→true uninstalls the engine-owned footprint and keeps the
// template; true→false installs.
type PatchRequest struct {
	Version     *string   `json:"version,omitempty"`
	Pin         *bool     `json:"pin,omitempty"`
	Disabled    *bool     `json:"disabled,omitempty"`
	Description *string   `json:"description,omitempty"`
	Requires    *[]string `json:"requires,omitempty"`
	Install     *string   `json:"install,omitempty"`
	Uninstall   *string   `json:"uninstall,omitempty"`
	// Origin sets Tool.Origin; "" clears it.
	Origin *string `json:"origin,omitempty"`
	// Probe sets Tool.Probe, taking effect at the next probe with no job;
	// "" clears it.
	Probe *string `json:"probe,omitempty"`
	// Python sets Tool.Python; "" clears it. A change on an enabled entry
	// reinstalls it.
	Python *string `json:"python,omitempty"`
	// VersionArgs sets Tool.VersionArgs, taking effect at the next probe with
	// no job. An empty list clears them, so the probe only requires an answer
	// to --version (a source-less template takes the catalog's when hydrated).
	VersionArgs *[]string `json:"version_args,omitempty"`
	// AllowScripts sets Tool.AllowScripts. A change on an enabled entry
	// reinstalls it.
	AllowScripts *bool `json:"allow_scripts,omitempty"`
	// Prereleases sets Tool.Prereleases, taking effect at the next update with
	// no job.
	Prereleases *bool `json:"prereleases,omitempty"`
	// Force names the enabled entries that may be disabled with a tool they
	// need. When one that needs it is not named, nothing changes and the
	// answer is a *DependentsError with all of them, as for Remove.
	Force []string `json:"force,omitempty"`
}

type patchOutcome struct {
	source          string
	cascaded        []string
	versionChanged  bool
	pythonChanged   bool
	scriptsChanged  bool
	disabledChanged bool
	nowDisabled     bool
	pinChanged      bool
	requiresChanged bool
	// unmetDeps is a requires change on an enabled row that names a
	// dependency with no enabled row, which only an install provides.
	unmetDeps bool
}

// Patch merges fields into an existing tool (PatchRequest says what each
// does) and enqueues the job the transition needs: an install on enable or,
// on an enabled tool, a version or python change, an apt: pin change where
// apt is available, or a requires change naming a dependency with no enabled
// row; a footprint uninstall on disable. Returns nil without a job. To change
// a tool's source, remove it and add it again.
func (e *Engine) Patch(name string, req PatchRequest) (*Job, error) {
	var (
		out patchOutcome
		res reservation
	)
	done, aerr := e.admit()
	if aerr != nil {
		return nil, aerr
	}
	defer done()
	err := e.store.MutateManifest(func(m *Manifest) error {
		if err := patchManifest(m, name, &req, &out, e.cat()); err != nil {
			return err
		}
		kind, names := out.job(name)
		if kind == "" {
			return nil
		}
		var rerr error
		res, rerr = e.queue.reserve(kind, names, nil)
		return rerr
	})
	return e.commitJob(res, err)
}

// holdToPin makes an apt: row's dpkg hold equal its manifest pin, the hold
// the engine wants: apt upgrades a package as another install's dependency,
// and a hold is the only thing apt respects. It is the last step of every
// job that installs an apt: row, whatever the install did. It reads the row
// now rather than the job's copy, so a Remove during the job adds no hold,
// and a Patch during it is settled by the job that Patch queued behind this
// one. Other sources, a removed row and a host without apt are a no-op.
func (e *Engine) holdToPin(ctx context.Context, name string) error {
	if !AptAvailable() {
		return nil
	}
	m, err := e.store.LoadManifest()
	if err != nil {
		return fmt.Errorf("apt hold: %w", err)
	}
	t, ok := m.Tools[name]
	pkg, isApt := strings.CutPrefix(t.Source, SourceApt+":")
	if !ok || !isApt {
		return nil
	}
	if err := e.inst.syncAptHold(ctx, pkg, t.Pin); err != nil {
		return fmt.Errorf("apt hold: %w", err)
	}
	return nil
}

// patchManifest applies one PatchRequest to the manifest: the dependent
// refusal (or, for those Force names, the disable cascade over enabledDependents) plus
// the field overlay, reading the one catalog snapshot c. Records what changed
// in out.
func patchManifest(m *Manifest, name string, req *PatchRequest, out *patchOutcome, c *Catalog) error {
	t, ok := m.Tools[name]
	if !ok {
		return ErrNotFound
	}
	// The checks run here rather than in Patch because they depend on this
	// row's source, and the refusal precedes every mutation below.
	if err := validatePatch(&t, req); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	deps, err := disablesUnder(m, c, name, &t, req)
	if err != nil {
		return err
	}
	*out = applyPatch(&t, req)
	if out.disabledChanged && req.Version == nil && (!t.Pin || t.Version == "") {
		t.Version = cmp.Or(c.heldVersion(name, &t), t.Version)
	}
	if err := validatePatched(c, name, &t, out); err != nil {
		return err
	}
	m.Tools[name] = t
	out.unmetDeps = out.requiresChanged && !t.Disabled && !depsSatisfied(m, name, &t, c.Backends)
	// A dependent left enabled would declare intent against a disabled
	// prerequisite, and Reconcile would enable the prerequisite again.
	for _, d := range deps {
		dt := m.Tools[d]
		dt.Disabled = true
		m.Tools[d] = dt
		out.cascaded = append(out.cascaded, d)
	}
	return nil
}

// disablesUnder is the enabled dependents of name's row t when req disables
// it, which is refused unless req.Force names all of them.
func disablesUnder(m *Manifest, c *Catalog, name string, t *Tool, req *PatchRequest) ([]string, error) {
	if req.Disabled == nil || !*req.Disabled || t.Disabled {
		return nil, nil
	}
	deps := enabledDependents(m, dependentsIndex(m, c), name)
	if !agreed(deps, req.Force) {
		return nil, &DependentsError{Dependents: deps}
	}
	return deps, nil
}

// validatePatch refuses a version the row's source rejects and a requires
// entry that is not a tool name.
func validatePatch(t *Tool, req *PatchRequest) error {
	if req.Version != nil && !validVersion(t.Source, *req.Version) {
		return versionRejected(t.Source)
	}
	if req.Requires != nil {
		if err := validateRequires(*req.Requires); err != nil {
			return err
		}
	}
	return nil
}

// applyPatch overlays the request's set fields onto t, reporting the
// transitions for job selection.
func applyPatch(t *Tool, req *PatchRequest) patchOutcome {
	out := patchOutcome{
		source:          t.Source,
		versionChanged:  overlay(&t.Version, req.Version),
		pythonChanged:   overlay(&t.Python, req.Python),
		scriptsChanged:  overlay(&t.AllowScripts, req.AllowScripts),
		disabledChanged: overlay(&t.Disabled, req.Disabled),
		pinChanged:      overlay(&t.Pin, req.Pin),
	}
	out.nowDisabled = t.Disabled
	if req.Prereleases != nil {
		t.Prereleases = req.Prereleases
	}
	if req.Description != nil {
		t.Description = *req.Description
	}
	if req.Requires != nil {
		out.requiresChanged = !slices.Equal(*req.Requires, t.Requires)
		t.Requires = *req.Requires
	}
	if req.Install != nil {
		t.Install = *req.Install
	}
	if req.Uninstall != nil {
		t.Uninstall = *req.Uninstall
	}
	if req.Origin != nil {
		t.Origin = *req.Origin
	}
	if req.Probe != nil {
		t.Probe = strings.TrimSpace(*req.Probe)
	}
	if req.VersionArgs != nil {
		t.VersionArgs = *req.VersionArgs
	}
	return out
}

// overlay sets field to v where the request gave one, and reports a change.
func overlay[T comparable](field, v *T) bool {
	if v == nil || *v == *field {
		return false
	}
	*field = *v
	return true
}

func (out *patchOutcome) job(name string) (kind string, names []string) {
	switch {
	case out.disabledChanged && out.nowDisabled:
		return JobKindDisable, append([]string{name}, out.cascaded...)
	case out.disabledChanged && !out.nowDisabled,
		(out.versionChanged || out.pythonChanged || out.scriptsChanged) && !out.nowDisabled,
		out.pinChanged && sourceKind(out.source) == SourceApt && !out.nowDisabled && AptAvailable(),
		out.unmetDeps:
		return JobKindInstall, []string{name}
	default:
		return "", nil
	}
}

// enabledDependents lists, sorted, the ENABLED manifest rows that need name
// in idx (dependentsIndex): directly (Requires or the implied backend of their
// source kind) or through any other row or adoptable catalog entry, disabled
// or not, as Reconcile's install plan crosses both. It is the set a forced
// disable or remove takes: a dependent left enabled would make Reconcile
// restore what went. Disabled rows are never named and never block; the
// install plan adopts or enables their dependencies when they are enabled.
func enabledDependents(m *Manifest, idx map[string][]string, name string) []string {
	return slices.DeleteFunc(cascadeOf(idx, name), func(n string) bool {
		t, ok := m.Tools[n]
		return !ok || t.Disabled
	})
}

// dependentsIndex maps every name to what needs it directly along planEdges:
// every manifest row, disabled or not, and the catalog entry of each absent
// name they reach. One walk builds every name's reverse edges, so Inventory
// does not re-scan the manifest per tool.
func dependentsIndex(m *Manifest, c *Catalog) map[string][]string {
	out := map[string][]string{}
	seen := map[string]bool{}
	for stack := slices.Collect(maps.Keys(m.Tools)); len(stack) > 0; {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[n] {
			continue
		}
		seen[n] = true
		for _, dep := range planEdges(m, c, n) {
			out[dep] = append(out[dep], n)
			stack = append(stack, dep)
		}
	}
	return out
}

// cascadeOf walks idx from name to a fixed point and returns every entry
// reached, sorted, name excluded (a cycle leads back to it).
func cascadeOf(idx map[string][]string, name string) []string {
	seen := map[string]bool{name: true}
	var out []string
	for next := []string{name}; len(next) > 0; {
		n := next[0]
		next = next[1:]
		for _, d := range idx[n] {
			if !seen[d] {
				seen[d] = true
				out = append(out, d)
				next = append(next, d)
			}
		}
	}
	slices.Sort(out)
	return out
}

// Install re-enqueues an install for an existing, enabled tool (retry /
// install-missing). Installing a disabled template is refused with
// ErrDisabled: install is policy-neutral, enabling rides Patch.
func (e *Engine) Install(name string) (*Job, error) {
	done, err := e.admit()
	if err != nil {
		return nil, err
	}
	defer done()
	m, err := e.store.LoadManifest()
	if err != nil {
		return nil, err
	}
	t, ok := m.Tools[name]
	if !ok {
		return nil, ErrNotFound
	}
	if t.Disabled {
		return nil, ErrDisabled
	}
	return e.queue.Enqueue(JobKindInstall, []string{name})
}

// Update enqueues an update job over every unpinned, enabled tool (or
// the given names). A name that is not a valid tool name refuses the call,
// named by its index, before anything is enqueued.
func (e *Engine) Update(names ...string) (*Job, error) {
	for i, n := range names {
		if !validToolName(n) {
			return nil, fmt.Errorf("names[%d] is not a valid tool name, which is %s", i, toolRefRule)
		}
	}
	return e.queue.Enqueue(JobKindUpdate, names)
}

// Remove uninstalls a tool and deletes its entry. When enabled entries need it,
// directly or through another entry (disabled or not) or a catalog tool their
// install would add, they are removed too if with names every one of them. If it
// leaves one out, nothing changes and the answer is a *DependentsError with all of
// them. So a person who said yes to some names never loses another tool, and names
// that no longer need it do no harm. A disabled entry between them stays.
//
// The job carries every removed name, and their entries, so that source-specific
// cleanup still knows the sources once the rows are gone. dependents are those that
// went along, or those that stand in the way.
func (e *Engine) Remove(name string, with ...string) (job *Job, dependents []string, err error) {
	var res reservation
	removed := map[string]Tool{}
	done, aerr := e.admit()
	if aerr != nil {
		return nil, nil, aerr
	}
	defer done()
	err = e.store.MutateManifest(func(m *Manifest) error {
		// One catalog snapshot per removal, taken under the manifest's lock: a swap
		// partway through a cascade would change the rules mid-decision.
		c := e.cat()
		if merr := removeFromManifest(m, name, with, &dependents, removed, c); merr != nil {
			return merr
		}
		names := backendsLast(slices.Sorted(maps.Keys(removed)), func(n string) string { return removed[n].Source }, c.Backends)
		var rerr error
		res, rerr = e.queue.reserve(JobKindUninstall, names, removed)
		return rerr
	})
	job, err = e.commitJob(res, err)
	return job, dependents, err
}

// essential reports whether c declares name essential. It reads the live
// catalog rather than the manifest row on purpose: a product that stops
// depending on a tool releases it immediately instead of waiting for
// something to re-resolve the row.
func essential(c *Catalog, name string) bool {
	ce, ok := c.Lookup(name)
	return ok && ce.Essential
}

// agreed reports whether named holds each of deps.
func agreed(deps, named []string) bool {
	return !slices.ContainsFunc(deps, func(d string) bool { return !slices.Contains(named, d) })
}

// removeFromManifest deletes name and every entry enabledDependents names from m,
// recording the removed entries. It refuses with *DependentsError when with leaves
// one of those out.
func removeFromManifest(m *Manifest, name string, with []string, dependents *[]string, removed map[string]Tool, c *Catalog) error {
	t, ok := m.Tools[name]
	if !ok {
		return ErrNotFound
	}
	// Before the dependents check, so the answer does not depend on
	// whether anything happens to require it.
	if essential(c, name) {
		return &EssentialError{Tool: name}
	}
	*dependents = enabledDependents(m, dependentsIndex(m, c), name)
	if !agreed(*dependents, with) {
		return &DependentsError{Dependents: *dependents}
	}
	// A cascade must not take an essential row down with it. Refusing the
	// whole call is the honest answer: the caller asked for a set, and
	// removing part of it would leave the user believing the rest went too.
	for _, d := range *dependents {
		if essential(c, d) {
			return &EssentialError{Tool: name, Dependent: d}
		}
	}
	removed[name] = t
	delete(m.Tools, name)
	for _, d := range *dependents {
		removed[d] = m.Tools[d]
		delete(m.Tools, d)
	}
	return nil
}

// Reconcile enqueues the convergence job (see ReconcileMissing and
// ReconcileFull). A queued reconcile is returned rather than duplicated and a
// full queue never refuses one, so err means a manifest or state read
// failure or shutdown. ReconcileFull's update pass is best effort here: a refusal is only
// logged, and ReconcileAndUpdate reports it.
//
// enqueued is false, with a nil job and a nil error, when the manifest is
// empty and no state row exists; a readiness gate branches on enqueued first.
func (e *Engine) Reconcile(mode ReconcileMode) (jv *Job, enqueued bool, err error) {
	if mode != ReconcileFull {
		jv, err = e.reconcile()
		return jv, jv != nil, err
	}
	jv, _, err = e.ReconcileAndUpdate()
	if jv == nil {
		return nil, false, err
	}
	if err != nil {
		e.log.Warn("tools.update.not_queued", "detail", "The update of the tools could not start.", "reason", err)
	}
	return jv, true, nil
}

// ReconcileAndUpdate is Reconcile(ReconcileFull) reporting both phases: the
// reconcile job and the update job queued behind it, each to Wait on. All nil
// means there is nothing to converge. A nil reconcile with err means the
// reconcile was refused and no update was tried; a reconcile with err means
// the update pass was refused (ErrQueueFull, ErrShuttingDown) while the
// reconcile still runs.
func (e *Engine) ReconcileAndUpdate() (reconcile, update *Job, err error) {
	reconcile, err = e.reconcile()
	if reconcile == nil || err != nil {
		return nil, nil, err
	}
	update, err = e.queue.Enqueue(JobKindUpdate, nil)
	return reconcile, update, err
}

// reconcile enqueues the reconcile job, or returns nil with a nil error when
// the manifest is empty and no state row exists.
func (e *Engine) reconcile() (*Job, error) {
	done, err := e.admit()
	if err != nil {
		return nil, err
	}
	defer done()
	m, err := e.store.LoadManifest()
	if err != nil {
		return nil, err
	}
	st, err := e.store.State()
	if err != nil {
		return nil, err
	}
	if len(m.Tools) == 0 && len(st.Tools) == 0 {
		return nil, nil
	}
	return e.queue.Enqueue(JobKindReconcile, nil)
}

// EnsureInstalled synchronously guarantees a tool: present in the
// manifest (created from the catalog when missing), enabled, installed
// with its dependencies as Reconcile would leave them, and on PATH. This
// is the programmatic "a product action needs this binary now" path (a
// forge login installing gh, an MCP flow installing
// node); unlike Install it DOES enable a disabled template, because the
// user explicitly invoked the feature that needs the tool.
func (e *Engine) EnsureInstalled(ctx context.Context, name string) error {
	if t, own := e.own.tools[name]; own {
		return e.ensureOwn(ctx, name, &t)
	}
	row, ready, err := e.ensureVerdict(ctx, name)
	if err != nil {
		return err
	}
	// A ctx that ended, before or during the probe, proves nothing either
	// way: return the cancellation, never nil or an install.
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if ready {
		return nil
	}
	jv, err := e.ensureJob(ctx, name, row)
	if err != nil {
		return err
	}
	return e.waitInstalled(ctx, name, jv)
}

// waitInstalled waits for job, an install of name, and returns its error.
func (e *Engine) waitInstalled(ctx context.Context, name string, job *Job) error {
	final, err := e.queue.Wait(ctx, job.ID)
	if err != nil {
		return err
	}
	if final.State != JobDone {
		if cause := final.Err(); cause != nil {
			return fmt.Errorf("install %s: %w", name, cause)
		}
		return fmt.Errorf("install %s: %s", name, orDefault(final.Error, final.State))
	}
	return nil
}

// ensureVerdict judges name as the install job would, after hydration: its
// manifest row, nil when there is none, and whether the row and its
// dependencies are ready.
func (e *Engine) ensureVerdict(ctx context.Context, name string) (row *Tool, ready bool, err error) {
	done, err := e.admit()
	if err != nil {
		return nil, false, err
	}
	defer done()
	err = e.hydrateStatic()
	if err != nil {
		return nil, false, err
	}
	m, err := e.store.LoadManifest()
	if err != nil {
		return nil, false, err
	}
	st, err := e.store.State()
	if err != nil {
		return nil, false, err
	}
	t, ok := m.Tools[name]
	if !ok {
		return nil, false, nil
	}
	return &t, !t.Disabled && e.closureConverged(ctx, m, &st, name), nil
}

// ensureJob starts what name still lacks by row, nil for none. Another call or
// another server can have added or enabled it since row was read.
func (e *Engine) ensureJob(ctx context.Context, name string, row *Tool) (*Job, error) {
	switch {
	case row == nil:
		if j, err := e.Add(ctx, &AddRequest{Name: name}); !errors.Is(err, ErrExists) {
			return j, err
		}
	case row.Disabled:
		if j, err := e.Patch(name, PatchRequest{Disabled: new(false)}); j != nil || err != nil {
			return j, err
		}
	}
	return e.Install(name)
}

func orDefault(s, def string) string {
	if s != "" {
		return s
	}
	return def
}

// --- job execution ---

// executeJob runs one dequeued job on the worker goroutine. Install,
// update, and reconcile jobs hydrate catalog knowledge first (under the
// store lock, before any probe or planning — ordering is load-bearing:
// a legacy unmanaged binary satisfying the probe would otherwise leave
// a sparse entry source-less and wedge the update path).
func (e *Engine) executeJob(ctx context.Context, j *job, output func(string)) error {
	ctx = withKill(ctx, e.kill)
	e.inst.output = output
	defer func() { e.inst.output = func(string) {} }()
	e.named, e.noAnswer = j.names, false
	e.remakeFolders()
	switch j.kind {
	case JobKindInstall, JobKindUpdate, JobKindReconcile:
		if err := e.hydrateStatic(); err != nil {
			return err
		}
		// After a failed one too: the tools that did land may have changed what a
		// server runs on.
		defer e.queueServerCheck()
	}
	switch j.kind {
	case JobKindInstall, JobKindUninstall, JobKindDisable, JobKindUpdate, JobKindOwn, JobKindCheckServers:
		// JobKindReconcile waits only when it finds something to do.
		release, err := e.lockWork(ctx, output)
		if err != nil {
			return err
		}
		defer release()
	}
	switch j.kind {
	case JobKindUninstall, JobKindDisable:
		defer e.bringBack(ctx, j.names)
	}
	switch j.kind {
	case JobKindInstall:
		return e.runInstall(ctx, j, j.names, output)
	case JobKindUninstall:
		return e.runUninstall(ctx, j)
	case JobKindDisable:
		return e.runDisable(ctx, j.names, output)
	case JobKindUpdate:
		return e.runUpdate(ctx, j, output)
	case JobKindReconcile:
		return e.runReconcile(ctx, j, output)
	case JobKindOwn:
		return e.runOwn(ctx, j.names[0], output)
	case JobKindCheckServers:
		return e.checkServers(ctx, output)
	case JobKindCatalogRefresh:
		// No hydration first: the refresh REPLACES the knowledge
		// hydration reads. Sparse entries pick up the fresh catalog on
		// their next install/update/reconcile job.
		return e.runCatalogRefresh(ctx, output)
	default:
		return fmt.Errorf("unknown job kind %q", j.kind)
	}
}

// bringBack has the names installed again that a job has just removed and the list
// wants by now, unless a job of this server is to install them. Another server can
// have added or enabled one, and found it still there, before this job's turn came.
func (e *Engine) bringBack(ctx context.Context, names []string) {
	m, err := e.store.LoadManifest()
	if err != nil || ctx.Err() != nil {
		return
	}
	_, waiting, _ := e.Jobs()
	for _, n := range names {
		t, ok := m.Tools[n]
		if ok && !t.Disabled && !slices.ContainsFunc(waiting, func(j *Job) bool { return slices.Contains(j.Names, n) }) {
			e.queueReconcile()
			return
		}
	}
}

// hydrateStatic completes sparse manifest entries from the catalog:
// every entry with no source gets the catalog's static fields merged
// and persisted (source, requires, install/uninstall/probe,
// description, default version). Purely offline — version resolution
// for actively-installed tools happens per-tool in installTool. Names
// the catalog doesn't know stay sparse, as do entries whose version or
// python the catalog's source refuses; they fail their own install
// (resolveInstallTarget) rather than failing the whole job here.
func (e *Engine) hydrateStatic() error {
	c := e.cat()
	// A read first: a merge is refused over a held unreadable tools.json even
	// when it would write nothing, and every job runs this before planning.
	m, err := e.store.LoadManifest()
	if err != nil {
		return err
	}
	if !hydrateRows(c, m) {
		return nil
	}
	err = e.store.MutateManifest(func(m *Manifest) error {
		if !hydrateRows(c, m) {
			return errHydratedAlready
		}
		return nil
	})
	if errors.Is(err, errHydratedAlready) {
		return nil
	}
	return err
}

// hydrateRows hydrates every row of m the catalog completes and reports
// whether any merged.
func hydrateRows(c *Catalog, m *Manifest) bool {
	merged := false
	for name := range m.Tools {
		t := m.Tools[name]
		if h, ok := hydrated(c, name, &t); ok {
			m.Tools[name] = h
			merged = true
		}
	}
	return merged
}

// errHydratedAlready aborts hydrateStatic's write when no row merged, so a
// converged EnsureInstalled does not rewrite tools.json (or fail on a
// read-only one).
var errHydratedAlready = errors.New("toolbelt: manifest already hydrated")

// validatePatched refuses a patched row tools.json would refuse, judging a
// template the patch enabled as hydration will complete it (validateMerged).
func validatePatched(c *Catalog, name string, t *Tool, out *patchOutcome) error {
	if out.disabledChanged && !out.nowDisabled {
		return validateMerged(c, name, t)
	}
	if err := validateTool(t); err != nil {
		return rowFailure(name, err)
	}
	return nil
}

// validateMerged checks an enabled row as hydration will complete it, so a
// template the catalog merge would refuse is never switched on.
func validateMerged(c *Catalog, name string, t *Tool) error {
	h := *t
	if h.Source == "" {
		if ce, ok := c.Lookup(name); ok {
			mergeCatalogDefaults(&h, &ce)
		}
	}
	if err := validateTool(&h); err != nil {
		return rowFailure(name, err)
	}
	return nil
}

// hydrated is the hydration rule for one row: a source-less row the catalog
// knows takes the catalog's static fields, unless the merge fails validation.
// ok reports a merge.
func hydrated(c *Catalog, name string, t *Tool) (h Tool, ok bool) {
	if t.Source != "" {
		return *t, false
	}
	cat, known := c.Lookup(name)
	if !known {
		return *t, false
	}
	h = *t
	mergeCatalogDefaults(&h, &cat)
	if validateTool(&h) != nil {
		return *t, false
	}
	return h, true
}

// runInstall installs the named tools plus any missing dependencies,
// dependencies first. The resolved plan is published on the job before
// the first install starts, so a consumer polling the inventory sees
// every tool the job will touch as installing rather than discovering
// dependency rows one at a time, each looking idle.
func (e *Engine) runInstall(ctx context.Context, j *job, names []string, output func(string)) error {
	m, err := e.store.LoadManifest()
	if err != nil {
		return err
	}
	p := e.installOrder(ctx, m, names)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	e.queue.setCovers(j, p.ordered)
	for _, n := range p.gone {
		output(fmt.Sprintf("%s %s, skipping", n, errRootGone))
	}
	for _, n := range p.enabled {
		output(fmt.Sprintf("enabling %s, required by %s", n, strings.Join(names, ", ")))
	}
	fails := e.recordUnplanned(m, p.unplanned, output)
	blockers := installBlockers{}
	// Resolved once for the whole plan: a catalog swap mid-job must not
	// change what counts as a dependency edge partway through.
	backends := e.backends()
	for _, n := range p.ordered {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if cause, blocked := blockers.cause(m, n, backends); blocked {
			e.recordBlocked(n, cause, output)
			blockers[n] = cause
			continue
		}
		if err := e.installTool(ctx, n, output); err != nil {
			fails.add(n, err)
			blockers[n] = blocker{err: err}
			output(fmt.Sprintf("ERROR %s: %s", n, errtext.Plain(err)))
		}
	}
	return fails.err()
}

// installError is the tools an install job could not install, each with
// its cause, in order.
type installError struct {
	names []string
	errs  []error
}

func (f *installError) add(name string, err error) {
	f.names = append(f.names, name)
	f.errs = append(f.errs, err)
}

// err is the job's error: nil, one tool's cause, or every cause behind the
// name list, so errors.As reaches any of them.
func (f *installError) err() error {
	switch len(f.names) {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("%s: %w", f.names[0], f.errs[0])
	default:
		return f
	}
}

func (f *installError) Error() string { return "failed: " + strings.Join(f.names, ", ") }

func (f *installError) Unwrap() []error { return f.errs }

func (e *Engine) recordUnplanned(m *Manifest, unplanned []planFailure, output func(string)) *installError {
	fails := &installError{}
	for _, u := range unplanned {
		fails.add(u.name, u.err)
		output(fmt.Sprintf("ERROR %s: %s", u.name, errtext.Plain(u.err)))
		rows := u.stranded
		if !slices.Contains(rows, u.name) {
			rows = append(rows, u.name)
		}
		for _, n := range rows {
			if _, ok := m.Tools[n]; !ok {
				continue
			}
			if serr := e.recordFailure(n, u.err); serr != nil {
				e.log.Error("tools.failure.not_recorded", "detail", "Why a tool cannot be installed could not be saved.", "what", "plan", "tool", n, "reason", serr)
			}
		}
	}
	return fails
}

type dependencyError struct {
	err  error
	name string
}

func (e *dependencyError) Error() string {
	return fmt.Sprintf("dependency %q failed: %v", e.name, e.err)
}

func (e *dependencyError) Unwrap() error { return e.err }

type installBlockers map[string]blocker

// blocker is one tool the job could not install. root names the dependency
// that stopped it, empty for a tool that failed on its own; err is the root
// failure's cause either way, so a blocked row can carry it.
type blocker struct {
	err  error
	root string
}

// cause names the tool that makes installing n pointless — a dependency
// that failed in this job, or the ROOT failure behind a dependency that
// was itself blocked. The plan is dependency-first, so one pass
// propagates a failure through the whole chain behind it.
//
// Attempting a doomed dependent would make it blame itself: with node
// unable to run, pyright fails with `npm failed: exit status 127`.
func (b installBlockers) cause(m *Manifest, n string, backends map[string]string) (blocker, bool) {
	t, ok := m.Tools[n]
	if !ok {
		return blocker{}, false
	}
	for _, dep := range depsOf(n, &t, backends) {
		stop, stopped := b[dep]
		if !stopped {
			continue
		}
		if stop.root != "" {
			return stop, true
		}
		return blocker{root: dep, err: stop.err}, true
	}
	return blocker{}, false
}

// recordBlocked reports a tool the job skipped and puts the reason on its
// status row, so the row names the tool that actually broke instead of
// keeping whatever error a previous attempt left there.
func (e *Engine) recordBlocked(name string, cause blocker, output func(string)) {
	output(fmt.Sprintf("%s: skipped, %s failed", name, cause.root))
	if serr := e.recordFailure(name, &dependencyError{name: cause.root, err: cause.err}); serr != nil {
		e.log.Error("tools.failure.not_recorded", "detail", "Why a tool was left out after another one failed could not be saved.", "what", "dependency", "tool", name, "reason", serr)
	}
}

// systemPackagesFirst moves apt: roots ahead of the rest, each group in its
// incoming order. A native build (cgo, node-gyp, a pip sdist) compiles against
// system packages it declares no edge to: apt installs without Recommends, so
// gcc arrives without libc6-dev's headers, and Go enables cgo whenever a C
// compiler is on PATH (https://pkg.go.dev/cmd/cgo).
func systemPackagesFirst(m *Manifest, names []string) []string {
	apt := make([]string, 0, len(names))
	var rest []string
	for _, n := range names {
		if sourceKind(m.Tools[n].Source) == SourceApt {
			apt = append(apt, n)
		} else {
			rest = append(rest, n)
		}
	}
	return append(apt, rest...)
}

// installOrder expands names with backend deps + Requires (adopting missing
// deps from the catalog, enabling disabled ones) and returns them
// dependency-first, apt roots before the others (systemPackagesFirst),
// updating m to match tools.json. Each root plans on its own and is
// all-or-nothing: its adoptions and enables are staged, then committed to
// tools.json and m in one write only when its whole chain plans. A failed root
// lands in unplanned with its staging and order entries discarded, so a later
// root adopts a shared new dependency itself and the other roots still install.
func (e *Engine) installOrder(ctx context.Context, m *Manifest, names []string) *installPlan {
	p := &installPlan{e: e, m: m, seen: map[string]bool{}}
	for _, n := range systemPackagesFirst(m, names) {
		if t, ok := m.Tools[n]; !ok || t.Disabled {
			p.gone = append(p.gone, n)
			continue
		}
		mark := len(p.ordered)
		p.stage = rootStage{root: n, tools: map[string]Tool{}, via: map[string][]string{}, held: map[string]string{}}
		err := p.visit(ctx, n, nil)
		if err == nil {
			err = p.commit()
		}
		if err != nil {
			for _, planned := range p.ordered[mark:] {
				delete(p.seen, planned)
			}
			p.ordered = p.ordered[:mark]
			if errors.Is(err, errRootGone) {
				p.gone = append(p.gone, n)
			} else {
				p.unplanned = append(p.unplanned, planFailure{name: n, err: err, stranded: p.stranded})
			}
		}
		p.stranded = nil
	}
	return p
}

// errRootGone aborts a root's plan whose row was removed or disabled since
// the job was queued: only a dependency is adopted or enabled.
var errRootGone = errors.New("removed or disabled since the job was queued")

// installPlan carries the shared state of the dependency-first DFS
// installOrder runs. m holds only committed entries; the root being
// walked sees its own staged ones through lookup.
type installPlan struct {
	e       *Engine
	m       *Manifest
	seen    map[string]bool
	ordered []string
	// enabled records the disabled templates this plan switched on as
	// obligatory dependencies, for the job log. Committed roots only.
	enabled   []string
	unplanned []planFailure
	stranded  []string
	// gone is the roots skipped with errRootGone.
	gone  []string
	stage rootStage
}

type rootStage struct {
	root  string
	tools map[string]Tool
	// via is each staged enable's ancestor path, so a commit that fails on
	// the enable can strand the same rows a planning failure there would.
	via map[string][]string
	// held is the version each staged enable is held at, where one is.
	held    map[string]string
	adopted []string
	enabled []string
}

type planFailure struct {
	err  error
	name string
	// stranded is the failed path's committed tools whose dependency could
	// not be planned. Staged entries are absent: nothing of them persists.
	stranded []string
}

func (p *installPlan) lookup(n string) (Tool, bool) {
	if t, ok := p.stage.tools[n]; ok {
		return t, true
	}
	t, ok := p.m.Tools[n]
	return t, ok
}

// commit writes the root's staged changes in one manifest mutation and
// copies the rows as written into m. An adoption yields to a row that
// appeared on disk meanwhile; an enable whose row vanished fails the root,
// strands the committed rows on its path, and the aborted mutation writes
// nothing.
func (p *installPlan) commit() error {
	s := &p.stage
	if len(s.tools) == 0 {
		return nil
	}
	written := make(map[string]Tool, len(s.tools))
	err := p.e.store.MutateManifest(func(mm *Manifest) error {
		if t, ok := mm.Tools[s.root]; !ok || t.Disabled {
			return errRootGone
		}
		if vanished := s.apply(mm); vanished != "" {
			p.stranded = append(p.stranded, s.committedPath(mm, vanished)...)
			return &dependencyError{name: vanished, err: ErrNotFound}
		}
		for n := range s.tools {
			written[n] = mm.Tools[n]
		}
		return nil
	})
	if err != nil {
		return err
	}
	maps.Copy(p.m.Tools, written)
	p.enabled = append(p.enabled, s.enabled...)
	return nil
}

// apply must run inside an abortable manifest mutation: a missing enable
// can follow adoptions it already wrote into mm.
func (s *rootStage) apply(mm *Manifest) (vanished string) {
	for _, n := range s.adopted {
		if _, exists := mm.Tools[n]; !exists {
			mm.Tools[n] = s.tools[n]
		}
	}
	for _, n := range s.enabled {
		t, ok := mm.Tools[n]
		if !ok {
			return n
		}
		t.Disabled = false
		// The row as it is now: the user can have pinned it since the plan.
		if !t.Pin || t.Version == "" {
			t.Version = cmp.Or(s.held[n], t.Version)
		}
		mm.Tools[n] = t
	}
	return ""
}

// committedPath is the vanished enable's ancestors that still have a row
// in mm. It reads mm, not the plan's manifest, because the same hand edit
// can delete an ancestor, and a status row needs a manifest row.
func (s *rootStage) committedPath(mm *Manifest, vanished string) []string {
	var rows []string
	for _, a := range s.via[vanished] {
		_, staged := s.tools[a]
		if _, onDisk := mm.Tools[a]; onDisk && !staged {
			rows = append(rows, a)
		}
	}
	return rows
}

// visit walks a tool's dependencies depth-first, appending each to the
// plan's order after its deps. A tool already on the stack is a cycle.
//
// A DISABLED dependency is ENABLED rather than refused: asking for a
// tool is asking for what it cannot run without (typescript-language-server
// with no typescript is a launcher with nothing to launch). The enable is
// staged like an adoption (installOrder owns when it persists), and mirrors
// the force-disable cascade's edge walk in the other direction.
func (p *installPlan) visit(ctx context.Context, n string, stack []string) error {
	if p.seen[n] {
		return nil
	}
	if slices.Contains(stack, n) {
		return fmt.Errorf("requires cycle through %q", n)
	}
	t, err := p.entry(ctx, n, stack)
	if err != nil {
		return err
	}
	stack = append(stack, n)
	for _, dep := range depsOf(n, &t, p.e.backends()) {
		if err := p.visit(ctx, dep, stack); err != nil {
			if _, staged := p.stage.tools[n]; !staged {
				p.stranded = append(p.stranded, n)
			}
			return err
		}
	}
	p.seen[n] = true
	p.ordered = append(p.ordered, n)
	return nil
}

func (p *installPlan) entry(ctx context.Context, n string, stack []string) (Tool, error) {
	t, ok := p.lookup(n)
	if !ok {
		nt, err := p.e.resolveNewTool(ctx, n, &AddRequest{Name: n})
		if err != nil {
			return Tool{}, &dependencyError{name: n, err: err}
		}
		t = nt
		p.stage.tools[n] = t
		p.stage.adopted = append(p.stage.adopted, n)
	}
	if t.Disabled && len(stack) > 0 {
		if err := validateMerged(p.e.cat(), n, &t); err != nil {
			return Tool{}, &dependencyError{name: n, err: err}
		}
		t.Disabled = false
		if held := p.e.cat().heldVersion(n, &t); held != "" && (!t.Pin || t.Version == "") {
			t.Version = held
			p.stage.held[n] = held
		}
		p.stage.tools[n] = t
		p.stage.enabled = append(p.stage.enabled, n)
		p.stage.via[n] = slices.Clone(stack)
	}
	return t, nil
}

// depsOf merges backend-implied deps with the entry's Requires. It is
// the ONE definition of a dependency edge: the install plan walks it, the
// remove/disable refusal derives its dependents from it, and so does the
// inventory's advisory dependents field, so none of the three can hold a
// different idea of what depends on what. Self-references are dropped
// (an entry named after its own backend, e.g. the `go` entry itself).
func depsOf(name string, t *Tool, backends map[string]string) []string {
	var deps []string
	kind, _, _ := strings.Cut(t.Source, ":")
	if d, ok := backendFor(backends, kind); ok && d != name {
		deps = append(deps, d)
	}
	for _, r := range t.Requires {
		if r != name && !slices.Contains(deps, r) {
			deps = append(deps, r)
		}
	}
	return deps
}

// depsSatisfied reports whether every depsOf edge of name has an enabled
// manifest row. Each dependency's own install state is its row's business; the
// edge only needs the row the install plan would otherwise adopt or enable.
func depsSatisfied(m *Manifest, name string, t *Tool, backends map[string]string) bool {
	for _, d := range depsOf(name, t, backends) {
		if dt, ok := m.Tools[d]; !ok || dt.Disabled {
			return false
		}
	}
	return true
}

// planEdges is n's depsOf edges as the install plan, which runs after
// hydration, walks them: its row's as hydrated, or for a name with no row the
// edges of the catalog entry the plan would adopt. A known catalog name's
// edges count whether or not its adopt later succeeds, so Reconcile keeps a
// row behind a failing adopt rather than uninstalling it and a cascade takes
// the rows in front of one; an unknown name has none. It reads no network.
func planEdges(m *Manifest, c *Catalog, n string) []string {
	t, ok := m.Tools[n]
	if ok {
		t, _ = hydrated(c, n, &t)
	} else {
		ce, known := c.Lookup(n)
		if !known {
			return nil
		}
		mergeCatalogDefaults(&t, &ce)
	}
	return depsOf(n, &t, c.Backends)
}

// installClosure is names and every name reached from them along planEdges.
func installClosure(m *Manifest, c *Catalog, names []string) map[string]bool {
	seen := map[string]bool{}
	stack := slices.Clone(names)
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[n] {
			continue
		}
		seen[n] = true
		stack = append(stack, planEdges(m, c, n)...)
	}
	return seen
}

// installTool installs one tool when not already at its manifest version,
// recording status either way; a sparse entry resolves and persists latest.
//
// The status write is the install's COMMIT POINT: superseded versions are
// pruned only after the new tree and its state record are both durable, so a
// crash or a full disk never leaves a pruned predecessor beside an unwritten
// state file. verifyInstalled sits between the two, so an install the probe
// does not read as installed fails with the predecessor still on disk. A
// downloaded version passes the same check before it is published, unless
// its row probes another tool's command.
func (e *Engine) installTool(ctx context.Context, name string, output func(string)) (err error) {
	t, err := e.resolveInstallTarget(ctx, name, output)
	if err != nil || t == nil {
		return err
	}
	if sourceKind(t.Source) == SourceApt {
		// WithoutCancel: installApt lifts the hold, so a cancelled job still owes it.
		defer func() { err = e.settleAptHold(context.WithoutCancel(ctx), name, err, output) }()
	}
	return e.installRow(ctx, name, t, output)
}

// installRow brings t onto disk when it is not there already.
func (e *Engine) installRow(ctx context.Context, name string, t *Tool, output func(string)) error {
	st, present, err := e.alreadyInstalled(ctx, name, t)
	if err != nil {
		return err
	}
	if present {
		output(fmt.Sprintf("%s %s already installed", name, t.Version))
		return e.clearRecordedFailure(name, &st)
	}
	if st.unproven() && st.recorded(t) && st.sameSource(t) && !st.Replaced.is(t) {
		if perr := e.prove(ctx, name, t, st.Replaced, output); perr != nil {
			return perr
		}
		return e.clearRecordedFailure(name, &st)
	}
	output(fmt.Sprintf("installing %s %s from %s", name, t.Version, t.Source))
	e.inst.check = func(ctx context.Context, dir string, bins []string) error {
		return e.checkStaged(ctx, name, t, dir, bins)
	}
	e.inst.cutoff = func(ctx context.Context) (time.Time, error) { return e.dependencyCutoff(ctx, t) }
	var signed int64
	e.inst.signed = func(ctx context.Context, address string, art downloaded) (err error) {
		signed, err = e.signedBy(ctx, name, t, &st, address, art)
		return err
	}
	defer func() { e.inst.check, e.inst.cutoff, e.inst.signed = nil, nil, nil }()
	before, err := e.noteReplaced(ctx, name, t, &st)
	if err != nil {
		return err
	}
	res, err := e.inst.install(ctx, name, t, e.aquaDef(t.Source), &st)
	if err != nil {
		return e.installFailed(ctx, name, t, &st, err, output)
	}
	res.signed = signed
	if serr := e.commitInstall(name, t, &res); serr != nil {
		return serr
	}
	e.pruneOtherSource(name, t, &st)
	e.inst.retireLinks(name, st.Bins, res.bins)
	if verr := e.prove(ctx, name, t, before, output); verr != nil {
		return verr
	}
	if res.version != "" && res.version != t.Version {
		if merr := e.followInstalledVersion(name, t, res.version, output); merr != nil {
			return merr
		}
	}
	e.pruneSuperseded(name, t, e.keepVersions)
	return nil
}

// alreadyInstalled returns name's state record and whether it already holds
// t's version, Python request and scripts on disk. A probe cut by ctx reads as
// missing, so ctx's error is returned and the job neither reinstalls nor
// records anything.
func (e *Engine) alreadyInstalled(ctx context.Context, name string, t *Tool) (ToolStatus, bool, error) {
	state, err := e.store.State()
	if err != nil {
		return ToolStatus{}, false, err
	}
	st := state.Tools[name]
	present := st.recorded(t) && !st.unproven() && e.probeInstalled(ctx, name, t, &st)
	return st, present, ctx.Err()
}

func (e *Engine) clearRecordedFailure(name string, st *ToolStatus) error {
	if st.LastError == "" {
		return nil
	}
	if err := e.store.setToolStatus(name, func(s *ToolStatus) { s.LastError = "" }); err != nil {
		return fmt.Errorf("record install state for %s: %w", name, err)
	}
	return nil
}

// followInstalledVersion writes the version an install landed on into the
// row's Version, so the manifest and the state name one version and the
// next Reconcile reads no drift. Only an unpinned apt: row gets here, since a
// pinned one fails its install check. The row is left as it is when it is no
// longer the row the job installed (sameRow), so that edit stands.
func (e *Engine) followInstalledVersion(name string, t *Tool, installed string, output func(string)) error {
	followed := false
	err := e.store.MutateManifest(func(m *Manifest) error {
		cur, ok := m.Tools[name]
		if !ok || cur.Pin || !sameRow(&cur, t) {
			return nil
		}
		cur.Version = installed
		m.Tools[name] = cur
		followed = true
		return nil
	})
	if err != nil {
		err = fmt.Errorf("record %s's installed version %s: %w", name, installed, err)
		if serr := e.recordFailure(name, err); serr != nil {
			e.log.Error("tools.failure.not_recorded", "detail", "Why a tool's version could not be written to tools.json could not be saved.", "what", "version", "tool", name, "reason", serr)
		}
		return err
	}
	if followed {
		output(fmt.Sprintf("%s installed at %s, not the recorded %s; an unpinned entry follows apt's candidate", name, installed, t.Version))
	}
	return nil
}

// settleAptHold runs holdToPin after an apt: install and joins its failure
// to the install's, recording a hold failure on the row.
func (e *Engine) settleAptHold(ctx context.Context, name string, installErr error, output func(string)) error {
	herr := e.holdToPin(ctx, name)
	if herr == nil {
		return installErr
	}
	output(fmt.Sprintf("ERROR %s: %s", name, errtext.Plain(herr)))
	err := errors.Join(installErr, herr)
	if serr := e.recordFailure(name, err); serr != nil {
		e.log.Error("tools.failure.not_recorded", "detail", "Why a Debian package could not be held at its version could not be saved.", "what", "hold", "tool", name, "reason", serr)
	}
	return err
}

// resolveInstallTarget prepares the entry installTool is about to act on:
// it reads the manifest row and resolves it (resolveRow), recording a
// resolve failure on the row as an install failure is. A nil Tool with a
// nil error means there is nothing to install — a disabled template,
// which is a no-op rather than a failure, so a reconcile pass carrying
// one does not fail the whole job.
func (e *Engine) resolveInstallTarget(ctx context.Context, name string, output func(string)) (*Tool, error) {
	m, err := e.store.LoadManifest()
	if err != nil {
		return nil, err
	}
	t, ok := m.Tools[name]
	if !ok {
		return nil, ErrNotFound
	}
	if t.Disabled {
		output(fmt.Sprintf("%s is disabled, so it was skipped", name))
		return nil, nil
	}
	if err := e.resolveRow(ctx, name, &t); verdict.Is(err, errUpdateRaced) {
		output(fmt.Sprintf("%s %s, skipping", name, errUpdateRaced))
		return nil, nil
	} else if err != nil {
		if serr := e.recordFailure(name, err); serr != nil {
			e.log.Error("tools.failure.not_recorded", "detail", "Why a tool's version was not found could not be saved.", "what", "lookup", "tool", name, "reason", serr)
		}
		return nil, err
	}
	return &t, nil
}

func (e *Engine) resolveRow(ctx context.Context, name string, t *Tool) error {
	if t.Source == "" {
		return e.unhydratedError(name, t)
	}
	if err := validateSource(t.Source, t.Install); err != nil {
		return err
	}
	if t.Version != "" {
		return nil
	}
	version, err := e.firstVersion(ctx, name, t)
	if err != nil {
		return err
	}
	if err := e.commitBump(name, t, version); err != nil {
		return err
	}
	t.Version = version
	return nil
}

// unhydratedError explains a row hydrateStatic left without a source: the
// catalog does not know it, or its source refuses the row's version or python.
func (e *Engine) unhydratedError(name string, t *Tool) error {
	if cat, ok := e.cat().Lookup(name); ok && cat.Source != "" {
		merged := *t
		mergeCatalogDefaults(&merged, &cat)
		if err := validateTool(&merged); err != nil {
			if re, ok := errors.AsType[*rowError](err); ok && re.field == fieldSource {
				return fmt.Errorf("the catalog's source for this entry is invalid: %w", err)
			}
			return fmt.Errorf("the catalog's source %s refuses this entry: %w", merged.Source, err)
		}
	}
	return fmt.Errorf("no install knowledge exists for %q because it is not in the catalog and no source was given", name)
}

// commitInstall records what landed. This write is the install's COMMIT
// POINT, so a failure here fails the job with the PREVIOUS state intact
// and nothing pruned, and a retry converges.
func (e *Engine) commitInstall(name string, t *Tool, res *installOutcome) error {
	if err := e.store.setToolStatus(name, func(s *ToolStatus) {
		s.InstalledVersion = cmp.Or(res.version, t.Version)
		s.InstalledAt = time.Now().UTC()
		s.Python = t.Python
		s.AllowScripts = t.AllowScripts
		s.SkippedScripts = res.skippedScripts
		s.Bins = res.bins
		s.PMBins = res.pmBins
		s.Checksum = res.checksum
		switch {
		case res.signed != 0:
			s.Signed, s.SignedBy = s.InstalledVersion, res.signed
		case !res.kept:
			s.Signed, s.SignedBy = "", 0
		}
		s.LastError = ""
		if !s.sameSource(t) {
			s.Replaced = ReplacedVersion{}
		}
		s.Source = t.Source
		if s.Refused.Choice == refusalOf(t) {
			s.Refused = RefusedVersion{}
		}
	}); err != nil {
		return fmt.Errorf("record install state for %s: %w", name, err)
	}
	e.probes.forget(name)
	e.servers.forget(name)
	// An apt install changes the host's package set, and it changes it for
	// DEPENDENCIES too, so the discovered list has to be re-derived rather
	// than adjusted for the one name. Invalidated here rather than on a
	// timer: this is the moment a reader is looking, and it is the only
	// moment the answer can have changed.
	if res.apt && e.aptSeen != nil {
		e.aptSeen.Invalidate()
	}
	return nil
}

// verifyInstalled fails the install unless the inventory's probe reads what
// it published as installed, so a done job never leaves a row Reconcile
// would install again. It runs after the status write and before pruning,
// so a failed check keeps the predecessor on disk. before is the version this
// one was installed over, zero for none. A check ctx cut short returns ctx's
// error and records nothing against the row.
func (e *Engine) verifyInstalled(ctx context.Context, name string, t *Tool, before ReplacedVersion, output func(string)) error {
	state, err := e.store.State()
	if err != nil {
		return err
	}
	st := state.Tools[name]
	v := e.probeTool(ctx, name, t, &st)
	if before.crashed(&v) {
		v = crashVerdict(probeName(probeBin(name, t, recordedBins(name, t, &st))), t.VersionArgs, v.exit)
	}
	if !v.OK {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		err := installCheckError(fmt.Sprintf("installed %s but its install check failed: %s%s", st.InstalledVersion, v.Reason, scriptsHint(st.SkippedScripts)), &v)
		output(fmt.Sprintf("ERROR %s: %s", name, errtext.Plain(err)))
		if serr := e.recordFailure(name, err); serr != nil {
			e.log.Error("tools.failure.not_recorded", "detail", "Why a tool failed its check could not be saved.", "what", "check", "tool", name, "reason", serr)
		}
		return err
	}
	if st.Replaced.Version == "" {
		return nil
	}
	return e.store.setToolStatus(name, func(s *ToolStatus) { s.Replaced = ReplacedVersion{} })
}

// recordFailure stores an install failure on the tool's status row.
func (e *Engine) recordFailure(name string, cause error) error {
	return e.store.setToolStatus(name, func(s *ToolStatus) { s.LastError = storedError(cause) })
}

// storedError is the one rendering of an error kept for later display: a
// tool's last_error and the catalog's last refresh error.
func storedError(err error) string {
	return textsafe.SanitizeSingleLine(errtext.Plain(err))
}

// pruneOtherSource removes the versions of the source st was installed from, when t
// asks for another: none can stand in for t. It runs as soon as the record names
// t's, whatever the check after that says.
func (e *Engine) pruneOtherSource(name string, t *Tool, st *ToolStatus) {
	if !st.sameSource(t) {
		e.pruneSuperseded(name, t, -1)
	}
}

// pruneSuperseded applies the retention policy to a tool's versioned
// install trees, after its new version is durably recorded. Only aqua and
// release sources publish versioned trees; the other backends own a single
// unversioned dir that must never be swept.
func (e *Engine) pruneSuperseded(name string, t *Tool, keep int) {
	if kind, _, _ := strings.Cut(t.Source, ":"); kind != SourceAqua && kind != SourceRelease {
		return
	}
	e.inst.pruneOldVersions(name, t.Version, keep)
}

// runUninstall removes the named tools' installs. The job carries the
// removed manifest entries (Remove deletes them before enqueueing), so
// source-specific cleanup — npm/pip package removal, manual uninstall
// commands — runs with the real Tool definition. A failed backend uninstall
// fails the job and the rest still run.
func (e *Engine) runUninstall(ctx context.Context, j *job) error {
	st, err := e.store.State()
	if err != nil {
		return err
	}
	var errs []error
	for _, n := range j.names {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e.inst.output(fmt.Sprintf("uninstalling %s", n))
		t, ok := j.removed[n]
		if !ok {
			// No definition available (shouldn't happen): bin/opt
			// cleanup still covers the user-visible footprint.
			t = Tool{Source: SourceManual}
		}
		status := st.Tools[n]
		if err := e.dropFootprint(ctx, n, &t, &status); err != nil {
			if !errors.Is(err, errBackendUninstall) {
				return errors.Join(append(errs, err)...)
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// dropFootprint uninstalls n and drops its state row. A failed backend
// uninstall (errBackendUninstall) still drops the row, since its bins and opt
// dir are gone and nothing retries it; any other failure keeps the row.
func (e *Engine) dropFootprint(ctx context.Context, n string, t *Tool, status *ToolStatus) error {
	err := e.inst.uninstall(ctx, n, t, status)
	if err != nil && !errors.Is(err, errBackendUninstall) {
		return err
	}
	if derr := e.store.dropToolStatus(n); derr != nil {
		return errors.Join(err, fmt.Errorf("drop install state for %s: %w", n, derr))
	}
	e.probes.forget(n)
	e.servers.forget(n)
	return err
}

// runDisable uninstalls the engine-owned footprint of each name. A manifest
// row is a disabled template that stays; any other name is an orphaned state
// row (a crash between Remove's manifest write and its job), whose real Tool
// died with the manifest row, so only its recorded bins and opt dir go. A name
// with no owned state is left alone. Backends run last, a failure never stops
// the rest, and the failures return joined.
func (e *Engine) runDisable(ctx context.Context, names []string, output func(string)) error {
	m, err := e.store.LoadManifest()
	if err != nil {
		return err
	}
	st, err := e.store.State()
	if err != nil {
		return err
	}
	tool := func(n string) (Tool, bool) {
		if t, ok := m.Tools[n]; ok {
			return t, true
		}
		return Tool{Source: SourceManual}, false
	}
	var errs []error
	for _, n := range backendsLast(names, func(n string) string { t, _ := tool(n); return t.Source }, e.cat().Backends) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		status := st.Tools[n]
		if !status.owned() {
			output(fmt.Sprintf("%s has no engine-owned install, so the template was kept", n))
			continue
		}
		t, template := tool(n)
		if template {
			output(fmt.Sprintf("disabling %s, uninstalling it and keeping the template", n))
		} else {
			output(fmt.Sprintf("sweeping orphaned install state: %s", n))
		}
		if err := e.dropFootprint(ctx, n, &t, &status); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// runUpdate refreshes latest-version data and reinstalls outdated,
// unpinned, enabled tools (or the explicit names). A failed version check
// does not stop the walk: the job checks and installs the rest, then fails
// naming every tool whose check failed rather than reporting it up to date.
func (e *Engine) runUpdate(ctx context.Context, j *job, output func(string)) error {
	m, err := e.store.LoadManifest()
	if err != nil {
		return err
	}
	names := j.names
	targets := names
	if len(targets) == 0 {
		for n := range m.Tools {
			targets = append(targets, n)
		}
		slices.Sort(targets)
	}
	var bumped []string
	var failed []error
	raced := false
	for _, n := range targets {
		did, lerr, err := e.updateOne(ctx, m, n, len(names) > 0, output)
		switch {
		case verdict.Is(err, errUpdateRaced):
			raced = true
		case err != nil:
			return errors.Join(err, errors.Join(failed...))
		case lerr != nil:
			failed = append(failed, fmt.Errorf("%s: version check: %w", n, lerr))
		case did:
			bumped = append(bumped, n)
		}
	}
	checks := errors.Join(failed...)
	if len(bumped) == 0 {
		if checks == nil && !raced {
			output("everything up to date")
		}
		return checks
	}
	if err := e.runInstall(ctx, j, bumped, output); err != nil {
		return errors.Join(err, checks)
	}
	return checks
}

// errUpdateRaced refuses a version write whose row changed during the
// version check.
var errUpdateRaced = errors.New("changed during the version check")

// updateOne checks one tool for another version than its row's and records the
// bump in the manifest, reporting whether it committed one. Disabled
// templates stay offline; pinned tools are skipped unless explicitly named;
// manual tools have no upstream source. lookup is the failed version check;
// err is errUpdateRaced for a skipped bump, or a manifest failure, which ends
// the job. commitBump owns the rule that a Patch or Remove during the network
// lookup wins.
func (e *Engine) updateOne(ctx context.Context, m *Manifest, n string, explicit bool, output func(string)) (did bool, lookup, err error) {
	t, ok := m.Tools[n]
	if !ok || t.Disabled || t.Source == SourceManual || t.Source == "" {
		return false, nil, nil
	}
	if t.Pin && !explicit {
		output(fmt.Sprintf("%s pinned at %s, skipping", n, t.Version))
		return false, nil, nil
	}
	d, err := e.updateTarget(ctx, n, &t, m.updateAge(explicit))
	if t.Version != "" && verdict.Is(err, errNoRelease) {
		output(fmt.Sprintf("%s stays at %s: %s", n, t.Version, errtext.Plain(err)))
		return false, nil, nil
	}
	if err != nil {
		output(fmt.Sprintf("%s: version check failed: %s", n, errtext.Plain(err)))
		return false, err, nil
	}
	d.tell(n, m.releaseAge(), output)
	latest := d.take
	if latest == t.Version {
		again, serr := e.stillToInstall(n, &t, explicit)
		return again, nil, serr
	}
	if leave, failed, serr := e.leavesAlone(ctx, n, &t, latest, explicit, output); leave || serr != nil {
		return false, failed, serr
	}
	err = e.commitBump(n, &t, latest)
	if errors.Is(err, errUpdateRaced) {
		output(fmt.Sprintf("%s %s, skipping", n, errUpdateRaced))
		return false, nil, err
	}
	if err != nil {
		return false, nil, err
	}
	output(fmt.Sprintf("updating %s from %s to %s", n, t.Version, latest))
	return true, nil, nil
}

// commitBump writes latest onto n's row, refusing with errUpdateRaced when
// the row is no longer the one checked (sameRow).
func (e *Engine) commitBump(n string, checked *Tool, latest string) error {
	return e.store.MutateManifest(func(m *Manifest) error {
		cur, ok := m.Tools[n]
		if !ok || !sameRow(&cur, checked) {
			return errUpdateRaced
		}
		cur.Version = latest
		m.Tools[n] = cur
		return nil
	})
}

// stillToInstall reports whether a person's update of n finds its row at the newest
// version, t's, and another one in use, since the install failed or was stopped.
func (e *Engine) stillToInstall(n string, t *Tool, explicit bool) (bool, error) {
	if !explicit {
		return false, nil
	}
	state, err := e.store.State()
	if err != nil {
		return false, err
	}
	s := state.Tools[n]
	return s.InstalledVersion != "" && s.InstalledVersion != t.Version, nil
}

// sameRow reports whether cur still has the source, version, pin, prereleases
// and disabled flag a version check or an install read from checked.
func sameRow(cur, checked *Tool) bool {
	return cur.Source == checked.Source && cur.Version == checked.Version && cur.Pin == checked.Pin && sameWord(cur.Prereleases, checked.Prereleases) && cur.Disabled == checked.Disabled
}

// sameWord reports whether a and b say the same, nothing included.
func sameWord(a, b *bool) bool { return a == b || a != nil && b != nil && *a == *b }

// candidateUninstallable reports why a newer version must not be written
// into the manifest, or "" when it may be. It runs before the bump is
// persisted: a manifest pinned to an uninstallable version fails every
// job until a rebuild or hand edit, while skipping keeps the working
// version. The aqua check covers registry drift against the tool's
// aqua definition; the release check (one asset listing) covers an
// upstream that renamed its assets between releases. A listing that
// fails is lookup, a failed version check, not a skip.
func (e *Engine) candidateUninstallable(ctx context.Context, n string, t *Tool, latest string) (reason string, lookup error) {
	if aq := e.aquaDef(t.Source); aq != nil {
		if _, err := aq.ResolveSpec(latest); err != nil {
			return fmt.Sprintf("%s: %s not resolvable by its aqua definition, keeping %s: %v",
				n, latest, t.Version, err), nil
		}
	}
	kind, ref, _ := strings.Cut(t.Source, ":")
	if kind != SourceRelease {
		return "", nil
	}
	rr, err := parseReleaseRef(ref)
	if err != nil {
		return "", err
	}
	assets, _, err := e.inst.listReleaseAssets(ctx, rr, latest)
	if err != nil {
		return "", err
	}
	if _, err := chooseReleaseAssetWithHints(assets, n, runtime.GOARCH, t.Release); err != nil {
		return fmt.Sprintf("%s: %s has no installable asset, keeping %s: %v", n, latest, t.Version, err), nil
	}
	return "", nil
}

// runReconcile converges disk state to manifest intent, both ways: orphaned
// state rows and disabled-but-owned footprints are uninstalled in one
// runDisable pass (freeing names), then missing enabled entries install. A
// failed uninstall fails the job but never stops the installs, except an
// unreadable state or manifest file, which installs would write over.
// Zero network when converged.
func (e *Engine) runReconcile(ctx context.Context, j *job, output func(string)) error {
	p, release, err := e.lockedReconcileWork(ctx, output)
	if err != nil {
		return err
	}
	defer release()
	if p.invalid > 0 {
		output(fmt.Sprintf("leaving %d tools-state.json entries alone: their keys are not valid tool names", p.invalid))
	}
	if p.none() {
		output("everything converged")
		return nil
	}
	missing, extras, orphans := p.missing, p.extras, p.orphans
	if len(extras) > 0 {
		output(fmt.Sprintf("uninstalling disabled tools: %s", strings.Join(extras, ", ")))
	}
	errs := []error{e.runDisable(ctx, slices.Concat(orphans, extras), output)}
	if err := ctx.Err(); err != nil {
		return err
	}
	if errors.Is(errs[0], ErrStateUnreadable) || errors.Is(errs[0], ErrManifestInvalid) {
		return errs[0]
	}
	if len(missing) > 0 {
		output(fmt.Sprintf("installing missing tools: %s", strings.Join(missing, ", ")))
		errs = append(errs, e.runInstall(ctx, j, missing, output))
	}
	return errors.Join(errs...)
}

// reconcileSets is what a reconcile finds to do, by tool name.
type reconcileSets struct {
	missing, extras, orphans []string
	// invalid counts the state rows whose key is no tool name.
	invalid int
}

func (p *reconcileSets) none() bool { return len(p.missing)+len(p.extras)+len(p.orphans) == 0 }

// reconcileWork is reconcilePlan on both lists as they are now.
func (e *Engine) reconcileWork(ctx context.Context) (p reconcileSets, err error) {
	m, err := e.store.LoadManifest()
	if err != nil {
		return p, err
	}
	st, err := e.store.State()
	if err != nil {
		return p, err
	}
	p.missing, p.extras, p.orphans, p.invalid = e.reconcilePlan(ctx, m, &st)
	return p, ctx.Err()
}

// lockedReconcileWork is reconcileWork with other servers kept out until release is
// called. An app's start waits for this job, so it waits for another server only
// where there is something to do.
func (e *Engine) lockedReconcileWork(ctx context.Context, output func(string)) (p reconcileSets, release func(), err error) {
	release, free := e.work.Try()
	if !free {
		if p, err = e.reconcileWork(ctx); err != nil || p.none() {
			return p, func() {}, err
		}
		if release, err = e.lockWork(ctx, output); err != nil {
			return p, nil, err
		}
	}
	// After a wait too: the other server may have done it.
	if p, err = e.reconcileWork(ctx); err != nil {
		release()
		return p, nil, err
	}
	return p, release, nil
}

// reconcilePlan classifies the manifest and state rows into the
// reconcile work sets: enabled-but-missing installs, disabled-but-owned
// footprints, and orphaned state rows (owned footprint, no manifest
// row). A disabled row or an orphan the missing installs depend on is
// neither: their plan enables or adopts it, and uninstalling it first would
// only reinstall it. A state key that is not a valid tool name is never an
// orphan: it is only counted in invalid, since a hand-edited key could name
// any path.
func (e *Engine) reconcilePlan(ctx context.Context, m *Manifest, st *State) (missing, extras, orphans []string, invalid int) {
	c := e.cat()
	backends := c.Backends
	for n := range m.Tools {
		t := m.Tools[n]
		status := st.Tools[n]
		switch {
		case t.Disabled && status.owned():
			extras = append(extras, n)
		case !t.Disabled && !e.converged(ctx, m, n, &t, &status, backends):
			missing = append(missing, n)
		}
	}
	needed := installClosure(m, c, missing)
	extras = slices.DeleteFunc(extras, func(n string) bool { return needed[n] })
	for n := range st.Tools {
		if !validToolName(n) {
			invalid++
			continue
		}
		status := st.Tools[n]
		if _, inManifest := m.Tools[n]; !inManifest && status.owned() && !needed[n] {
			orphans = append(orphans, n)
		}
	}
	slices.Sort(missing)
	slices.Sort(extras)
	slices.Sort(orphans)
	return missing, extras, orphans, invalid
}

// converged is probeInstalled on an install with the row's Python request and scripts at
// the row's version, with an enabled row for every dependency, and for an apt:
// row also a dpkg hold equal to its pin, dpkg at its version when pinned and no
// stale record (aptRecordStale), so Reconcile applies a hand-edited version or
// requires and repairs what a failed apt-mark or install, a recreated container
// or a hand-run apt left wrong. An unreadable dpkg record is not converged, so
// the install that follows records why.
func (e *Engine) converged(ctx context.Context, m *Manifest, name string, t *Tool, s *ToolStatus, backends map[string]string) bool {
	if s.unproven() || !s.sameSource(t) || s.Python != t.Python || s.AllowScripts != t.AllowScripts || versionDrifted(t, s) || !depsSatisfied(m, name, t, backends) {
		return false
	}
	pkg, ok := strings.CutPrefix(t.Source, SourceApt+":")
	if !ok || !AptAvailable() {
		return e.probeInstalled(ctx, name, t, s)
	}
	ctx, release := e.bound(ctx, probeTimeout)
	defer release()
	st, err := aptQuery(ctx, pkg)
	want := aptRequest(t)
	return err == nil && st.installed && st.held == t.Pin && (want == "" || st.version == want) &&
		!aptRecordStale(s, st)
}

// closureConverged reports whether name and every row its install plan walks
// are enabled and converged, each against its own state record.
func (e *Engine) closureConverged(ctx context.Context, m *Manifest, st *State, name string) bool {
	c := e.cat()
	for n := range installClosure(m, c, []string{name}) {
		t, ok := m.Tools[n]
		status := st.Tools[n]
		if !ok || t.Disabled || !e.converged(ctx, m, n, &t, &status, c.Backends) {
			return false
		}
	}
	return true
}

// versionDrifted reports a recorded install at another version than the
// manifest names. An empty side is no request: a sparse row resolves latest
// only when it installs, and a row with no state record is a legacy binary
// Reconcile leaves alone.
func versionDrifted(t *Tool, s *ToolStatus) bool {
	return t.Version != "" && s.InstalledVersion != "" && t.Version != s.InstalledVersion
}

// aquaDef returns the catalog's aqua definition for an aqua: source.
func (e *Engine) aquaDef(source string) *AquaPackage {
	kind, ref, _ := strings.Cut(source, ":")
	if kind != SourceAqua {
		return nil
	}
	c := e.cat()
	for k := range c.Entries {
		if c.Entries[k].Source == source && c.Entries[k].Aqua != nil {
			return c.Entries[k].Aqua
		}
	}
	// Fallback: a github_release definition naming only the repository, so
	// an aqua ref outside the catalog resolves its latest version; with no
	// asset it cannot install.
	owner, repo := refRepo(ref)
	if repo == "" {
		return nil
	}
	return &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: owner, RepoName: repo}
}

// toolNameGrammar states validToolName's rule for refusal text.
const toolNameGrammar = "one path segment of 1 to 80 ASCII letters, digits or '.', '-', '_', '+', '@', and not '.' or '..'"

// A scoped npm package name is the usual tool name with a slash, so these
// refusal texts say what to do with one.
const (
	toolNameRule = toolNameGrammar + " (keep an npm scope in the source, as in npm:@scope/name)"
	toolRefRule  = toolNameGrammar + " (name the tool by its key, not by its npm package)"
)

// validToolName gates manifest keys. A name is one path segment because it is
// joined onto the opt dir, whose join uninstall hands to os.RemoveAll, and is
// the one-segment {name} of the REST routes.
func validToolName(name string) bool {
	if name == "" || len(name) > 80 || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		if !validToolNameRune(r) {
			return false
		}
	}
	return true
}

// validToolNameRune reports whether r is an allowed tool-name character.
func validToolNameRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case r == '.' || r == '-' || r == '_' || r == '+' || r == '@':
		return true
	default:
		return false
	}
}

// validateSource checks a source's structure. Its errors name only the
// source kind, never the ref.
func validateSource(source, install string) error {
	if source == SourceManual {
		if strings.TrimSpace(install) == "" {
			return errors.New("manual tools need an install command")
		}
		return nil
	}
	kind, ref, ok := strings.Cut(source, ":")
	if !ok || ref == "" {
		return errors.New("source must be <kind>:<ref> or manual")
	}
	if kind == SourceRelease {
		_, err := parseReleaseRef(ref)
		return err
	}
	g, known := sourceRefGrammars[kind]
	if !known {
		return errors.New("source kind must be one of aqua, release, apt, npm, pip, cargo, go or manual")
	}
	if !g.valid(ref) {
		return errors.New(g.refusal)
	}
	return nil
}

// sourceRefGrammars is each source kind's ref check and its refusal. The apt
// grammar is the gate at the door: everything downstream treats the ref as a
// literal package name, so a token apt would read as an option, a version
// pin, an architecture qualifier or a removal is refused here.
var sourceRefGrammars = map[string]struct {
	valid   func(string) bool
	refusal string
}{
	SourceAqua:  {func(ref string) bool { return validRepoRef(ref, 2) }, "aqua source must be aqua:owner/repo"},
	SourceApt:   {aptValidName, "apt source must be apt:<package> with a valid Debian package name"},
	SourceNpm:   {validNpmRef, "npm source must be npm:<package> with a valid npm package name"},
	SourcePip:   {validPipRef, "pip source must be pip:<package> with a valid Python distribution name"},
	SourceCargo: {validCargoRef, "cargo source must be cargo:<crate> with a valid crate name"},
	SourceGo:    {validGoRef, "go source must be go:<package path> whose first element is a lowercase module host name"},
}

// validateTemplate checks a disabled row as far as it is filled in.
func validateTemplate(t *Tool) error {
	if err := validateSourceShape(t.Source); err != nil {
		return err
	}
	if t.Version != "" && !validVersion(t.Source, t.Version) {
		return versionRejected(t.Source)
	}
	return nil
}

// validateSourceShape is validateSource for a row that may not install yet
// (a template, a hydration merge): an empty source and a manual one without
// its command pass, since resolveRow refuses both before any install.
func validateSourceShape(source string) error {
	if source == "" || source == SourceManual {
		return nil
	}
	return validateSource(source, "")
}

// validateRequires refuses a dependency that is not a tool name before the
// install plan resolves it. The error names the entry's index, never its value.
func validateRequires(reqs []string) error {
	for i, r := range reqs {
		if !validToolName(r) {
			return fmt.Errorf("requires[%d] is not a valid tool name, which is %s", i, toolRefRule)
		}
	}
	return nil
}

// discoveredApt lists installed apt packages the manifest does not hold.
//
// Filtered against the manifest by NAME rather than by source, because an apt
// package can also be the thing a manual or release entry installed under the
// same name, and one thing must not appear in two inventory groups: the Tools
// row carries a delete control and this group carries none, so a reader would
// see the same package as both managed and not.
func (e *Engine) discoveredApt(ctx context.Context, m *Manifest) []AptPackage {
	if e.aptSeen == nil {
		return nil
	}
	ctx, release := e.bound(ctx, aptDiscoverTimeout)
	defer release()
	all := e.aptSeen.List(ctx)
	if len(all) == 0 {
		return nil
	}
	out := make([]AptPackage, 0, len(all))
	for _, p := range all {
		if _, managed := m.Tools[p.Name]; !managed {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
