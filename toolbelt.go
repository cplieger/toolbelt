// Package toolbelt provisions developer tools onto a persistent volume,
// declaratively. A manifest (tools.json) records intent; a compiled
// catalog carries install knowledge; the Engine reconciles installed
// state against intent through a single-flight job queue, never
// touching unmanaged files.
//
//	<ConfigDir>/tools.json       — user intent, re-read every operation.
//	<ConfigDir>/tools-state.json — engine-owned machine state.
//	<ToolsDir>/opt/<name>/<ver>/ — versioned install trees.
//	<ToolsDir>/bin               — the single PATH dir (symlinks).
//
// CatalogPath (compiled by cmd/toolcatalog) is read-only; a missing
// catalog degrades to manual and ecosystem sources only. Install
// sources: aqua-registry, npm, pip (via uv), cargo, go install, and a
// manual bash escape hatch.
//
// Host preconditions, owned by the server: its process neither ignores
// SIGCHLD nor reaps children it did not start (either breaks os/exec's Wait
// too), and /proc is mounted without hidepid unless it runs as root, since
// the engine finds a command's leftover processes in /proc.
package toolbelt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cplieger/go/ssrf/v2"
	"github.com/cplieger/toolbelt/v3/internal/custody"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// Source prefixes for Tool.Source. A source is "<kind>:<ref>" except
// SourceManual which stands alone.
const (
	SourceAqua    = "aqua"    // aqua:owner/repo — evaluated aqua-registry definition
	SourceNpm     = "npm"     // npm:package
	SourcePip     = "pip"     // pip:package (installed via uv)
	SourceCargo   = "cargo"   // cargo:crate
	SourceGo      = "go"      // go:package/path (what go install builds)
	SourceApt     = "apt"     // apt:package — Debian package, container layer
	SourceRelease = "release" // release:<github|gitlab>/owner/repo — forge release asset
	SourceManual  = "manual"  // user-provided install command
)

// ManifestVersion is the manifest schema version this engine reads and
// writes — the only version it accepts. A manifest with any other
// version (or one that fails to parse) is an error at engine start.
const ManifestVersion = 2

// Config wires an Engine. ConfigDir and ToolsDir are required, with no ".." component.
type Config struct {
	// OnJobChanged, when non-nil, receives every job state transition
	// (queued, running, done, failed, cancelled). Views carry no output
	// tail; stream output via OnJobOutput or poll Jobs(). It runs under the
	// job queue's lock, so it must not block or call the Engine. The job is
	// never nil.
	OnJobChanged func(*Job)
	// OnJobOutput, when non-nil, receives coalesced batches of a running
	// job's output lines (~150 ms cadence, each line at most 4 KiB, at most
	// 256 KiB per batch; a batch that dropped lines ends with a line
	// counting them, within the 256 KiB).
	OnJobOutput func(jobID string, lines []string)
	// GitHubToken, when non-nil, is called once per api.github.com request
	// (version checks, release listings) and for no other host, so a rotated
	// token reaches the next request. "" sends that request anonymously. An
	// error fails it with no anonymous retry; where the engine returns that
	// failure (Add, for example), errors.Is and errors.As reach the error.
	// Nil means every GitHub API request is anonymous. Must be safe for
	// concurrent use.
	GitHubToken func(ctx context.Context) (string, error)
	// Proxy picks the outbound proxy for the engine's own fetches (catalog
	// refresh, downloads, version lookups), the http.Transport.Proxy shape
	// httpclient.ProxyFunc returns; nil dials direct. The destination is still
	// address-checked, and an https proxy is verified against the system
	// roots. It is asked once per new connection with only scheme://host:port/,
	// so it decides on the URL alone and must be safe for concurrent use.
	// Installer children read HTTP_PROXY and friends themselves.
	Proxy func(*http.Request) (*url.URL, error)
	// Logger receives engine-level log lines. Nil means slog.Default().
	Logger *slog.Logger
	// Seed is the manifest written when none exists: by New on a fresh
	// volume, and by SyncManifest when it adopts a removed tools.json.
	// Nil seeds an empty manifest. See DefaultSeed.
	Seed *Manifest
	// ConfigDir holds tools.json + tools-state.json (the persistent
	// config volume root).
	ConfigDir string
	// ToolsDir is the install tree root (bin/, opt/, npm/, python/).
	ToolsDir string
	// CatalogPath is the compiled catalog baked into the consumer's
	// image (optional; missing = degraded search + named install errors
	// for catalog-dependent entries). With Refresh configured this is
	// the first-boot/offline fallback: a valid refresh cache under
	// ConfigDir takes precedence at construction.
	CatalogPath string
	// Refresh, when non-nil, enables runtime catalog refresh: fetches
	// the published catalog at Refresh.URL (on the engine-owned
	// schedule, or on demand via RefreshCatalog), verifies it against
	// Refresh.Require, caches it under ConfigDir, and swaps it in
	// atomically. The last good catalog stands on any failure. Nil
	// keeps the baked catalog static for the process lifetime.
	Refresh *CatalogRefresh
	// CatalogOverlays are consumer overlay JSON files (see
	// ApplyOverlay) applied to every catalog the engine loads, keeping
	// app-specific display patches independent of the published
	// artifact. A runtime overlay must embed any aqua definition inline
	// — there is no registry checkout to resolve from at runtime.
	CatalogOverlays []string
	// System names image-baked binaries surfaced read-only in
	// Inventory's System group (informational; not managed).
	System []string
	// TrustedUIDs lists users, beside root and this process's uid, whose
	// ownership of, or write access to, a managed root or a directory above
	// it VerifyRootIntegrity accepts: an account the operator knows is
	// already privileged on the host. New rejects a negative entry.
	TrustedUIDs []int
	// KeepVersions is how many SUPERSEDED versions of a tool to retain
	// under <ToolsDir>/opt/<name>/ (the current version is always kept),
	// so a bad update can be rolled back. 0 means DefaultKeepVersions; a
	// negative value keeps none.
	KeepVersions int
	// VerifyRootIntegrity makes New REFUSE to construct an Engine over
	// managed roots it cannot safely execute from (see rootintegrity.go).
	// Off by default; turn it on when the tool tree lives on an
	// operator-controlled volume and the process runs privileged. New
	// checks before it writes anything and again after it creates
	// ConfigDir and bin/. A failure returns ErrRootIntegrity as a
	// *RootIntegrityError (errors.As), logged at Error before New returns.
	VerifyRootIntegrity bool
}

// Engine is the tools subsystem: the single owner of the manifest and
// install tree, the job queue, and the catalog. Construct with New.
//
// The manifest store's single-writer guarantee is an in-process lock:
// every other process (a CLI, an agent) must go through the consumer's
// server rather than linking toolbelt against the same data dirs.
type Engine struct {
	// aptSeen lists installed apt packages with no manifest row: what the
	// image asked for and what a user or an agent installed in the shell.
	// Read-only, cached, invalidated when this engine runs an apt job.
	aptSeen *aptDiscovery
	store   *store
	// catalog is the live catalog, swapped atomically by the refresh
	// job. Readers take a snapshot via cat() and never see a partial
	// swap; a snapshot taken before a swap stays internally consistent
	// for the duration of that operation.
	catalog atomic.Pointer[Catalog]
	// aptIdx is the Debian package list: the apt search corpus and the
	// literal-name oracle the install gate consults. Lazily refreshed by
	// the first search that asks for apt results, never at boot (see
	// aptIndex).
	aptIdx          *aptIndex
	refresh         *CatalogRefresh
	refreshURL      weburl.URL
	client          *http.Client
	queue           *jobQueue
	inst            *installer
	versions        *versionResolver
	log             *slog.Logger
	catalogOverlays []string
	system          []string
	configDir       string
	toolsDir        string
	// life ends, cause ErrShuttingDown, when Shutdown begins; it carries kill.
	life    context.Context
	endLife context.CancelCauseFunc
	// kill ends the stop grace of every run the engine started (Shutdown).
	kill *killSwitch
	// shutDown closes once Shutdown's cleanup is done.
	shutDown chan struct{}
	// probes memoizes install probes: presence is always re-checked, the
	// execution verdict is cached per binary fingerprint.
	probes   probeCache
	catState catalogState
	// active counts the catalog schedule, every bound scope and every
	// admitted manifest change; lifeMu orders their Add before Shutdown's Wait.
	active       sync.WaitGroup
	lifeMu       sync.Mutex
	shutdownOnce sync.Once
	// keepVersions mirrors Config.KeepVersions (0 = DefaultKeepVersions).
	keepVersions int
}

// cat returns the current catalog snapshot.
func (e *Engine) cat() *Catalog { return e.catalog.Load() }

// backends is the source-kind-to-backend-tool map the dependency edge
// reads, taken from the loaded catalog. Nil is fine: backendFor falls
// back per kind, so an engine with no catalog at all still adopts the
// standard backends.
func (e *Engine) backends() map[string]string {
	c := e.cat()
	if c == nil {
		return nil
	}
	return c.Backends
}

// urlPolicyTransport validates every request URL (including redirect
// hops re-entering RoundTrip) against the SSRF URL policy before the
// underlying transport dials.
type urlPolicyTransport struct {
	next   http.RoundTripper
	policy ssrf.URLPolicy
}

func (t urlPolicyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.policy.Validate(req.URL.String()); err != nil {
		return nil, err
	}
	return t.next.RoundTrip(req)
}

// newEngineClient builds the engine's outbound HTTP client. Downloads
// and version checks go to registry-defined public URLs: validate every
// initial target and redirect before SafeTransport enforces public
// resolved and connected IPs at the dial boundary. Its refusal lines go to
// log; nil is slog.Default.
func newEngineClient(token func(context.Context) (string, error), proxy func(*http.Request) (*url.URL, error), log *slog.Logger) *http.Client {
	policy := ssrf.NewURLPolicy().WithLogger(log)
	return &http.Client{
		Transport: githubAPITransport{
			next: urlPolicyTransport{
				next:   ssrf.SafeTransport(ssrf.WithAllowedPorts(443), ssrf.WithProxy(proxy), ssrf.WithLogger(log)),
				policy: policy,
			},
			token:  token,
			limits: &rateLimitGate{},
		},
		CheckRedirect: policy.RedirectPolicy(dropReferer),
		// Per-attempt bound: retry loops (httpclient.GetBytes / httpclient.Do) sit
		// OUTSIDE client.Do, so this caps one attempt, not the sequence.
		Timeout: 15 * time.Minute,
	}
}

// dropReferer drops the Referer net/http has already set on a followed hop to
// the previous URL, whose path and query can carry a credential.
func dropReferer(req *http.Request, _ []*http.Request) error {
	req.Header.Del("Referer")
	return nil
}

// refreshURL is the configured refresh source, empty without one.
func refreshURL(r *CatalogRefresh) weburl.URL {
	if r == nil {
		return weburl.URL{}
	}
	return weburl.New(r.URL)
}

// validate checks the fields New refuses before it touches the disk.
func (cfg *Config) validate() error {
	if cfg.ConfigDir == "" || cfg.ToolsDir == "" {
		return errors.New("toolbelt: ConfigDir and ToolsDir are required")
	}
	// The root-integrity walk resolves ".." after a symlink while every managed
	// path is Join-cleaned, so the two would judge and write different directories.
	for _, f := range []struct{ name, dir string }{{"ConfigDir", cfg.ConfigDir}, {"ToolsDir", cfg.ToolsDir}} {
		if slices.Contains(strings.Split(f.dir, "/"), "..") {
			return fmt.Errorf("toolbelt: %s %q must not contain a \"..\" component", f.name, f.dir)
		}
	}
	for i, b := range cfg.System {
		if strings.Contains(b, "/") || !validToolName(b) {
			return fmt.Errorf("toolbelt: System[%d] is not a binary name, which is at most 80 letters, digits or '.', '-', '_', '+', '@'", i)
		}
	}
	for i, uid := range cfg.TrustedUIDs {
		if uid < 0 {
			return fmt.Errorf("toolbelt: TrustedUIDs[%d] is not a uid, which is a non-negative integer", i)
		}
	}
	return nil
}

// New constructs and starts an Engine: initializes the manifest files
// (seeding when absent; another schema version is an error), refuses a
// ConfigDir that fails a probe write, and launches the job worker.
//
// With Config.VerifyRootIntegrity set (that field says when it checks),
// an unfit managed root refuses construction with ErrRootIntegrity. New
// is the seam because Inventory and EnsureInstalled probe synchronously too.
func New(cfg *Config) (*Engine, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	trust := custody.Trust{UIDs: slices.Clone(cfg.TrustedUIDs)}
	log := cmp.Or(cfg.Logger, slog.Default())
	// Before newStore: initFiles writes tools.json and CREATES ConfigDir, so
	// an unfit root that already exists (a symlinked ConfigDir) is refused
	// before anything is written through it. Before the bin/ creation, which
	// resolves every ancestor component by name (only the leaf mkdir refuses
	// a symlink). And before newJobQueue, whose worker goroutine an error
	// returned afterwards would leak (the caller gets a nil Engine and can
	// never shut it down).
	if cfg.VerifyRootIntegrity {
		if err := verifyRootIntegrity(log, cfg.ConfigDir, cfg.ToolsDir, trust); err != nil {
			return nil, fmt.Errorf("toolbelt: %w", err)
		}
	}
	st := newStore(cfg.ConfigDir, cfg.Seed, log)
	if err := st.initFiles(); err != nil {
		return nil, fmt.Errorf("toolbelt: init manifest: %w", err)
	}
	if err := verifyConfigWritable(log, cfg.ConfigDir); err != nil {
		return nil, fmt.Errorf("toolbelt: %w", err)
	}
	// ensureManagedDir, not MkdirAll: this is where bin/ is normally BORN,
	// so it is the only place the mode the filesystem stored for it can
	// still be certified. linkBin re-establishes the same directory later
	// and enforces there too, but by then this call has already created it,
	// so leaving this one unverified would make that enforcement dead code
	// in every flow that goes through New.
	if err := ensureManagedDir(binDir(cfg.ToolsDir)); err != nil {
		return nil, err
	}
	// Again, now that ConfigDir, ToolsDir and bin/ exist: the first check
	// skipped any root that was absent, and New created those through
	// whatever mode the filesystem stores. Still before newJobQueue.
	if cfg.VerifyRootIntegrity {
		if err := verifyRootIntegrity(log, cfg.ConfigDir, cfg.ToolsDir, trust); err != nil {
			return nil, fmt.Errorf("toolbelt: %w", err)
		}
	}
	client := newEngineClient(cfg.GitHubToken, cfg.Proxy, log)
	e := &Engine{
		store:           st,
		refresh:         clampRefresh(cfg.Refresh),
		refreshURL:      refreshURL(cfg.Refresh),
		catalogOverlays: cfg.CatalogOverlays,
		client:          client,
		log:             log,
		configDir:       cfg.ConfigDir,
		toolsDir:        cfg.ToolsDir,
		system:          cfg.System,
		keepVersions:    cfg.KeepVersions,
	}
	e.initLife()
	e.initCatalog(cfg)
	e.queue = newJobQueue(cfg.OnJobChanged, cfg.OnJobOutput, log, e.executeJob)
	// One index, shared by the three things that need a package list: the
	// search corpus, the installer's literal-name oracle, and the version
	// resolver's apt-cache read. Constructed before both so neither can
	// hold a nil one.
	e.aptIdx = newAptIndex(log)
	logAptSupport(log)
	e.aptSeen = &aptDiscovery{}
	e.versions = newVersionResolver(client, e.aptIdx, log)
	e.inst = &installer{
		toolsDir: cfg.ToolsDir,
		client:   client,
		log:      log,
		output:   func(string) {},
		aptIdx:   e.aptIdx,
	}
	e.startCatalogSchedule()
	return e, nil
}

// Shutdown stops admitting jobs and manifest changes, signals every
// participant (the refresh schedule, an apt index refresh, the job worker,
// whose jobs get CancelCause CancelShutdown, and in-flight probes and apt
// reads, which return ErrShuttingDown), then waits for them and for a manifest
// write already begun, and returns nil. If ctx ends first, it SIGKILLs the
// group of each command still running and returns ctx.Err(); a host stopping
// inside the 2-minute apt grace may leave dpkg interrupted (ErrDpkgInterrupted).
// A later call waits for the same cleanup under its ctx.
func (e *Engine) Shutdown(ctx context.Context) error {
	e.shutdownOnce.Do(func() {
		e.queue.stop()
		e.aptIdx.stop()
		e.lifeMu.Lock()
		e.endLife(ErrShuttingDown)
		e.lifeMu.Unlock()
		go func() {
			e.queue.wait()
			e.aptIdx.wait()
			e.active.Wait()
			close(e.shutDown)
		}()
	})
	select {
	case <-e.shutDown:
	case <-ctx.Done():
		select {
		case <-e.shutDown:
		default:
			e.kill.fire()
			return ctx.Err()
		}
	}
	return nil
}

// initLife gives e what Shutdown ends: its life, kill switch and done channel.
func (e *Engine) initLife() {
	e.kill, e.shutDown = newKillSwitch(), make(chan struct{})
	life, endLife := context.WithCancelCause(context.Background())
	e.life, e.endLife = withKill(life, e.kill), endLife
}

// bound is the context of engine work outside a job: it ends after d, with
// parent, or when Shutdown begins, which waits until release is called.
func (e *Engine) bound(parent context.Context, d time.Duration) (ctx context.Context, release func()) {
	ctx, cancel := context.WithTimeout(withKill(parent, e.kill), d)
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	if e.shuttingDown() {
		cancel()
		return ctx, cancel
	}
	stop := context.AfterFunc(e.life, cancel)
	e.active.Add(1)
	return ctx, func() {
		stop()
		cancel()
		e.active.Done()
	}
}

// admit counts a manifest change in active until done is called, so Shutdown
// returns only after its write and job publication; ErrShuttingDown once
// Shutdown has begun.
func (e *Engine) admit() (done func(), err error) {
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	if e.shuttingDown() {
		return nil, ErrShuttingDown
	}
	e.active.Add(1)
	return e.active.Done, nil
}

// shuttingDown reports whether Shutdown has begun.
func (e *Engine) shuttingDown() bool { return errors.Is(context.Cause(e.life), ErrShuttingDown) }

// DefaultSeed returns a fresh copy of the shared starter manifest: the
// officially supported language servers for Go, TypeScript, Python and
// Rust, all disabled. Nothing downloads until enabled; install knowledge
// hydrates from the catalog at enable time.
//
// Backend runtimes and required packages are deliberately NOT seeded:
// the engine adopts a missing dependency at install time, so a seeded
// row would only be a second place for its version to drift.
func DefaultSeed() *Manifest {
	return &Manifest{
		Version: ManifestVersion,
		Comment: []string{
			"Tool templates. Entries with \"disabled\": true are preinstalled examples.",
			"To install one, set \"disabled\": false or use the tools API or UI,",
			"then restart or trigger a reconcile. Add more tools by name. Install",
			"knowledge, meaning the source, dependencies and version, comes from the",
			"built-in catalog.",
		},
		Tools: map[string]Tool{
			"gopls":                      {Disabled: true},
			"typescript-language-server": {Disabled: true},
			"pyright":                    {Disabled: true},
			"rust-analyzer":              {Disabled: true},
		},
	}
}
