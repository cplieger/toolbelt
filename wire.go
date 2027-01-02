package toolbelt

// Library-owned result shapes. These are the Engine's Go return types
// and, unchanged, the JSON wire shapes of the httpapi projection —
// consumers that generate client types (wiregen) alias them.

import "github.com/cplieger/go/core/jsonx"

// Job states.
const (
	JobQueued    = "queued"
	JobRunning   = "running"
	JobDone      = "done"
	JobFailed    = "failed"
	JobCancelled = "cancelled"
)

// CancelCause identifies WHO cancelled a job: a shutdown cancellation is
// routine, a caller cancellation is a deliberate act a consumer may want
// to alert on. Meaningful only for a job whose State is JobCancelled —
// a job that finished, failed, or timed out always carries
// CancelUnknown, even if a cancellation was requested and lost the race.
type CancelCause string

const (
	// CancelUnknown is the zero value: no cause was recorded. A
	// cancelled job carrying it was stopped through a path that names no
	// cause. Deliberately NOT equal to CancelShutdown or CancelCaller,
	// so a cancellation path added later cannot be silently read as
	// either one.
	CancelUnknown CancelCause = ""
	// CancelShutdown is cancellation initiated by Engine.Shutdown: the
	// running job's context is cancelled and queued jobs are drained
	// because the engine is shutting down. Routine.
	CancelShutdown CancelCause = "shutdown"
	// CancelCaller is cancellation initiated through Engine.CancelJob —
	// the httpapi POST {prefix}/jobs/{id}/cancel route, or product code
	// calling it directly. Deliberate.
	CancelCaller CancelCause = "caller"
)

// String renders a cause for logs, naming the zero value instead of
// printing an empty string.
func (c CancelCause) String() string {
	if c == CancelUnknown {
		return "unknown"
	}
	return string(c)
}

// Job kinds.
const (
	JobKindInstall        = "install"
	JobKindUninstall      = "uninstall" // Remove: footprint removed, entry deleted
	JobKindDisable        = "disable"   // Patch disabled:true: footprint removed, entry kept
	JobKindUpdate         = "update"
	JobKindReconcile      = "reconcile"       // converge disk to intent (install missing + disable extras)
	JobKindCatalogRefresh = "catalog-refresh" // fetch + verify + swap the published catalog
	JobKindOwn            = "own"             // install a tool of Config.Own
	JobKindCheckServers   = "check-servers"   // ask the language servers a job changed; installs nothing
)

// ErrorCodeForgeRateLimited is Job.ErrorCode for a job a GitHub or GitLab
// rate limit failed; Job.RateLimit then carries the detail.
const ErrorCodeForgeRateLimited = "forge_rate_limited"

// ErrorCodeDpkgInterrupted is Job.ErrorCode for an apt job failed with
// [ErrDpkgInterrupted].
const ErrorCodeDpkgInterrupted = "tool_dpkg_interrupted"

// ErrorCodeAptUnavailable is Job.ErrorCode for a job failed with
// [ErrAptUnavailable]; Job.Error is then the reason.
const ErrorCodeAptUnavailable = "tool_apt_unavailable"

// UnixMillis is a time on the wire, in Unix milliseconds.
type UnixMillis int64

// Range is the values a JavaScript number holds exactly, which a generated
// client relies on.
func (UnixMillis) Range() (lo, hi int64) { return 0, jsonx.MaxSafeInteger }

// Count is a count on the wire.
type Count int

// Range is the values a JavaScript number holds exactly, which a generated
// client relies on.
func (Count) Range() (lo, hi int64) { return 0, jsonx.MaxSafeInteger }

// ForgeRateLimit is a forge rate limit as [ForgeRateLimitOf] reads it.
type ForgeRateLimit struct {
	// Family is the forge whose limit stopped the read: "github" or
	// "gitlab", as forgeapi spells it.
	Family string `json:"family"`
	// ResetAt is when to read again, in Unix milliseconds, by the rule
	// docs/http-api.md gives for reset_at; absent for a spent budget that
	// names no time.
	ResetAt UnixMillis `json:"reset_at,omitempty"`
	// Authenticated reports that the client that read sends a credential.
	Authenticated bool `json:"authenticated"`
	// Secondary marks GitHub's secondary limit, on bursts of requests,
	// rather than its hourly one.
	Secondary bool `json:"secondary,omitempty"`
}

// Job is one queued/running/finished unit of engine work.
type Job struct {
	// failure is the error that failed the job, for Err.
	failure error
	// RateLimit is set alongside ErrorCode forge_rate_limited.
	RateLimit *ForgeRateLimit `json:"rate_limit,omitempty"`
	ID        string          `json:"id"`
	Kind      string          `json:"kind"`
	State     string          `json:"state"`
	Error     string          `json:"error,omitempty"`
	// ErrorCode classifies Error for a client; empty when the failure has
	// no code (the ErrorCode constants are the ones defined).
	ErrorCode string   `json:"error_code,omitempty"`
	Names     []string `json:"names,omitempty"`
	// CancelCause names who cancelled the job (State JobCancelled only).
	// Additive on the wire: omitted whenever the cause is unknown, so a
	// consumer that ignores the field sees exactly the payload it saw
	// before — JobCancelled keeps its meaning and value.
	CancelCause CancelCause `json:"cancel_cause,omitempty"`
	// OutputTail carries the job's most recent output lines (at most 500
	// lines and 256 KiB, each line at most 4 KiB); populated by Jobs() and
	// Wait only (live output streams via the Config.OnJobOutput callback).
	OutputTail []string `json:"output_tail,omitempty"`
	// Timestamps are Unix milliseconds.
	CreatedAt UnixMillis `json:"created_at"`
	StartedAt UnixMillis `json:"started_at,omitempty"`
	EndedAt   UnixMillis `json:"ended_at,omitempty"`
}

// Err returns the error that failed the job: nil unless State is JobFailed,
// and nil for a timeout, which Error alone describes. [ForgeRateLimitOf]
// reads a rate limit from it, and errors.Is [ErrDpkgInterrupted] and
// [ErrAptUnavailable]. Err is not on the wire; a client reads
// ErrorCode and RateLimit.
func (j *Job) Err() error { return j.failure }

// ToolInfo is one tool row in Inventory: the manifest entry joined with
// the engine's install state.
type ToolInfo struct {
	Name             string `json:"name"`
	Source           string `json:"source,omitempty"`
	Version          string `json:"version,omitempty"`
	Description      string `json:"description,omitempty"`
	Origin           string `json:"origin,omitempty"`
	InstalledVersion string `json:"installed_version,omitempty"`
	// Latest is the version an update of all tools would take, when it is
	// another than Version.
	Latest string `json:"latest,omitempty"`
	// WaitingVersion is a version that Settings.MinReleaseAgeDays still holds back,
	// until WaitingUntil. An update that names this tool takes its newest version.
	WaitingVersion string     `json:"waiting_version,omitempty"`
	WaitingUntil   UnixMillis `json:"waiting_until,omitempty"`
	// IncompleteVersion is the maker's newest release when it has no file for this
	// machine, so that an update passes it over.
	IncompleteVersion string `json:"incomplete_version,omitempty"`
	LastError         string `json:"last_error,omitempty"`
	// ServerError says, in one line, why an installed language server cannot
	// serve (CatalogEntry.LspCommand). It is empty when the server answered, took
	// too long to say, or was not asked since this start.
	ServerError string `json:"server_error,omitempty"`
	// Checksum reports how the INSTALLED artifact's integrity was
	// established (copied from ToolStatus.Checksum): "verified" or
	// "unverified" per the checksum the publisher or GitHub states, empty
	// when the question does not apply (not installed, or a source with
	// no artifact to checksum). A "no checksum" badge reads THIS, not
	// the source kind — 252 of the catalog's aqua entries declare no
	// checksum while the other 402 do.
	Checksum string `json:"checksum,omitempty"`
	// Provenance is "attested" when the publisher's own build signed the installed
	// file, as GitHub's attestation of it shows, and else empty.
	Provenance string   `json:"provenance,omitempty"`
	Requires   []string `json:"requires,omitempty"`
	// Commands names what an installed row puts on PATH, sorted: the bin
	// names the engine linked for it or, for an apt: row, the entries dpkg
	// records it placing directly in /usr/bin, /usr/sbin, /bin or /sbin.
	// Empty when the row is not installed or ships no command (a library).
	Commands []string `json:"commands,omitempty"`
	// Dependents names the ENABLED entries that need this tool, directly
	// (Requires or the implied backend of their source kind) or through
	// another entry, disabled or not, or a catalog tool their install would
	// add: the set a 409 names and a forced disable or remove takes, for a
	// consumer to show BEFORE sending one. Advisory
	// only: the engine re-derives the set under the manifest lock, so a
	// stale inventory is still refused.
	Dependents []string `json:"dependents,omitempty"`
	// InstalledAt is when the installed version was installed and
	// UpdatedAt when the row's install state last changed, failures
	// included, in Unix milliseconds. Both travel only with an installed
	// row, as Checksum does; InstalledAt is absent for a row installed
	// before the engine recorded it, until its next install.
	InstalledAt UnixMillis `json:"installed_at,omitempty"`
	UpdatedAt   UnixMillis `json:"updated_at,omitempty"`
	// SkippedScripts names, sorted, the npm packages of the last install whose
	// install script did not run, because AllowScripts was off. It is there too
	// when the tool then does not start.
	SkippedScripts []string `json:"skipped_scripts,omitempty"`
	Pin            bool     `json:"pin,omitempty"`
	// AllowScripts is Tool.AllowScripts.
	AllowScripts bool `json:"allow_scripts,omitempty"`
	// Prereleases says whether updates take prereleases: Tool.Prereleases, or for
	// a tool without it whether it is on one.
	Prereleases bool `json:"prereleases,omitempty"`
	Disabled    bool `json:"disabled,omitempty"`
	// Essential marks a tool this application NEEDS: the engine
	// refuses to remove it (ErrEssential), so a consumer renders it apart
	// from the tools a user chose and offers no delete control. Disable
	// remains available, which is the honest escape hatch.
	Essential bool `json:"essential,omitempty"`
	// Lsp marks a language-server entry (catalog knowledge); consumers
	// use it for the no-LSP-enabled warning and UI badges.
	Lsp        bool `json:"lsp,omitempty"`
	Installed  bool `json:"installed"`
	Installing bool `json:"installing"`
}

// AptPackage is one installed Debian package this engine does not
// manage: something a user or an agent installed in the shell.
// Read-only, with no manifest row behind it. Reported so a consumer's
// tools surface can answer "what is on this box" without pretending the
// engine installed it.
type AptPackage struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// SystemTool is one image-baked binary surfaced read-only (Config.System).
type SystemTool struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
}

// OwnToolInfo is one tool of Config.Own in Inventory.
type OwnToolInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Version is the one the app wants, InstalledVersion the one that works now,
	// empty for none. They differ while the wanted one cannot be had.
	Version          string `json:"version"`
	InstalledVersion string `json:"installed_version,omitempty"`
	// LastError is why the wanted version could not be installed or checked.
	LastError string `json:"last_error,omitempty"`
}

// Inventory is the full read-side snapshot: every manifest entry joined
// with state, the system group, and the active job.
type Inventory struct {
	Job    *Job         `json:"job,omitempty"`
	Tools  []ToolInfo   `json:"tools"`
	System []SystemTool `json:"system"`
	// Own are the tools the app itself fixed (Config.Own), sorted by name. No
	// call changes or removes one, and a tool of the same name in Tools is
	// another one.
	Own []OwnToolInfo `json:"own,omitempty"`
	// AptPackages are installed Debian packages with no manifest row: the
	// ones a user or an agent installed themselves. Absent when apt is not
	// this host's package manager, or when the enumeration failed — an
	// inventory that cannot answer says nothing rather than reporting an
	// empty box as a fact.
	AptPackages []AptPackage `json:"apt_packages,omitempty"`
}

// ReconcileMode selects how much a Reconcile job does.
type ReconcileMode int

const (
	// ReconcileMissing converges intent without network: installs
	// missing enabled entries, those installed at another version than
	// the manifest names or, for apt:, than dpkg reports when pinned or
	// after a failed install, and dependencies with no enabled entry,
	// sets each apt: entry's dpkg hold to its pin, uninstalls the
	// engine-owned footprint of disabled entries and orphaned state rows
	// no install needs. Zero fetches when already converged.
	ReconcileMissing ReconcileMode = iota
	// ReconcileFull is ReconcileMissing plus an update pass over
	// unpinned entries (enqueued as a separate update job).
	ReconcileFull
)

// CatalogInfo reports the live catalog's provenance and freshness (the
// Engine.CatalogInfo return and the httpapi GET catalog body).
type CatalogInfo struct {
	// Refs are the upstream registry tags the catalog was compiled
	// from and Commits the commit each named, keyed by the same registry
	// names; Generated its compile timestamp (RFC 3339), empty when the
	// document's does not parse. All are informational.
	Refs      map[string]string `json:"refs,omitempty"`
	Commits   map[string]string `json:"commits,omitempty"`
	Generated string            `json:"generated,omitempty"`
	// Source is where the live catalog came from, one of the
	// CatalogSource constants.
	Source string `json:"source"`
	// URL is the configured refresh source (empty when refresh is not
	// configured). The REST projection serves only its scheme and host.
	URL string `json:"url,omitempty"`
	// LastError is the most recent refresh failure ("" after a
	// successful refresh).
	LastError string `json:"last_error,omitempty"`
	Entries   Count  `json:"entries"`
	// Unavailable counts the entries the catalog knows about and cannot
	// install. Beside Entries it is the operator's read on whether a
	// registry bump changed what is reachable: a jump in this number with
	// Entries falling is upstream moving tools onto a backend the
	// compiler does not support.
	Unavailable Count `json:"unavailable"`
	// Skipped counts those of Unavailable that a newer engine can install.
	Skipped Count `json:"skipped,omitempty"`
	// FetchedAt is the last successful refresh (Unix milliseconds; 0
	// before the first).
	FetchedAt UnixMillis `json:"fetched_at,omitempty"`
	// Scheduled reports whether the interval of the refresh is positive, which
	// runs the engine-owned background schedule until Shutdown.
	Scheduled bool `json:"scheduled"`
}
