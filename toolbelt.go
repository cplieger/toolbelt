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
// The catalog at Config.CatalogPath (compiled by cmd/toolcatalog) is
// read-only; with Config.Refresh the engine may use a downloaded one
// instead (docs/catalog.md, Runtime refresh). Install sources:
// aqua-registry, npm, pip (via uv), cargo, go install, and a manual bash
// escape hatch.
//
// Host preconditions, owned by the server: its process neither ignores
// SIGCHLD nor reaps children it did not start (either breaks os/exec's Wait
// too), and /proc is mounted without hidepid unless it runs as root, since
// the engine finds a command's leftover processes in /proc.
package toolbelt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/pathinside"
	"github.com/cplieger/go/ssrf/v2"
	"github.com/cplieger/toolbelt/v3/internal/heldlog"
	"github.com/cplieger/toolbelt/v3/internal/serverlock"
	"github.com/cplieger/toolbelt/v3/internal/writers"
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
	SourceRelease = "release" // release:<github|gitlab>/<path> — forge release asset
	SourceManual  = "manual"  // user-provided install command
)

// ManifestVersion is the manifest schema version this engine reads and
// writes — the only version it accepts. A manifest with any other
// version (or one that fails to parse) is an error at engine start.
const ManifestVersion = 2

// Config wires an Engine. ConfigDir and ToolsDir are required, each an absolute path
// with no ".." component.
type Config struct {
	// OnJobChanged, when non-nil, receives every job state transition with
	// the job as it stood then (never nil, no output tail), outside the job
	// queue's lock; calls are ordered, each happening before the next. It
	// may call Inventory, Jobs, SearchWithCounts, CatalogInfo and CancelJob,
	// never Add, Patch, Install, Update, Remove, Reconcile,
	// ReconcileAndUpdate, RefreshCatalog, ReplaceManifest,
	// SyncManifest, Wait, EnsureInstalled or Shutdown. docs/how-it-works.md
	// says which goroutine calls it and what a call's return implies.
	OnJobChanged func(*Job)
	// OnJobOutput, when non-nil, receives coalesced batches of a running
	// job's output lines (~150 ms cadence, each line at most 4 KiB, at most
	// 256 KiB per batch; a batch that dropped lines ends with a line
	// counting them, within the 256 KiB).
	OnJobOutput func(jobID string, lines []string)
	// GitHub and GitLab answer the engine's github.com and gitlab.com API
	// reads (release sources, an aqua package's latest version): a
	// *forgeapi.Client that carries your credential, or an adapter of your
	// own; Proxy does not reach them. Nil means the engine opens one anonymous
	// forgeapi client for that instance itself, on its first read. That client,
	// which Proxy does reach, also reads once more what the forge refused to the
	// credential with a 403. errors.As
	// reaches the reader errors the engine keeps under its own;
	// docs/http-api.md says which, and what their text shows.
	GitHub ForgeReader
	GitLab ForgeReader
	// Proxy picks the outbound proxy for the engine's own fetches (catalog
	// refresh, downloads, version lookups), the http.Transport.Proxy shape
	// httpclient.ProxyFunc returns; nil dials direct. It decides on the URL
	// alone and must be safe for concurrent use. The address-checked fetches
	// ask it per new connection with only scheme://host:port/ and tunnel to the
	// checked address; the anonymous GitHub and GitLab clients ask it at each
	// open (after a failed one, or by first reads that overlap) and tunnel by
	// host name. Installer children read HTTP_PROXY and friends themselves.
	Proxy func(*http.Request) (*url.URL, error)
	// Logger receives engine-level log lines. Nil means slog.Default(). The
	// engine holds none of its locks while a line reaches it, so a handler may
	// call Inventory, Jobs, SearchWithCounts and CatalogInfo. One that calls
	// Shutdown, Wait or EnsureInstalled may wait on the call that logged. A
	// handler must not hold a lock its own Handle takes while it calls the
	// engine: the call's own lines can reach it before the call returns.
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
	// image (optional). With Refresh set, New may start from the refresh
	// cache instead (docs/catalog.md, Runtime refresh).
	CatalogPath string
	// Refresh, when non-nil, enables runtime catalog refresh from
	// Refresh.URL, on demand through RefreshCatalog and, with a positive
	// Interval, on a schedule; docs/catalog.md, Runtime refresh, has its
	// checks and failure rules. Nil keeps the baked catalog static for the
	// process lifetime.
	Refresh *CatalogRefresh
	// CatalogOverlays are consumer overlay JSON files (see
	// ApplyOverlay) applied to every catalog the engine loads, keeping
	// app-specific display patches independent of the published
	// artifact. A runtime overlay must embed any aqua definition inline:
	// there is no registry checkout to resolve from at runtime.
	CatalogOverlays []string
	// System names image-baked binaries surfaced read-only in
	// Inventory's System group (informational; not managed).
	System []string
	// Own are the tools the app itself cannot do without, by name, at the version
	// it was built for. They live below <ToolsDir>/own/, apart from the tools of a
	// person: no file lists them and no call changes them, so they install while
	// tools.json is broken. EnsureInstalled installs one, Installed says which
	// version works, and Inventory has them in Own.
	Own map[string]OwnTool
	// KeepVersions is how many SUPERSEDED versions of a tool to retain
	// under <ToolsDir>/opt/<name>/ (the current version is always kept),
	// so a bad update can be rolled back. 0 means DefaultKeepVersions; a
	// negative value keeps none.
	KeepVersions int
	// InstallerEnv names variables of this process that package managers,
	// manual scripts and version probes see, besides the fixed list in
	// docs/security-model.md, which holds the addresses of proxies and
	// registries with any password in them. No other variable is passed on.
	// Name one a registry or a script needs. A variable the engine sets itself,
	// such as GOBIN, keeps the engine's value, and apt sees none named here.
	InstallerEnv []string
}

// Engine is the tools subsystem: the single owner of the manifest and
// install tree, the job queue, and the catalog. Construct with New.
//
// Another server's Engine can use the same folders: each waits for what the other
// does there. Every other process (a CLI, an agent) must go through a server.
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
	aptIdx *aptIndex
	// refresh is nil without Config.Refresh. SetRefresh swaps it under refreshMu, which
	// guards endSchedule too, the end of the schedule that runs, nil for none.
	refresh         atomic.Pointer[refreshSource]
	endSchedule     context.CancelFunc
	refreshMu       sync.Mutex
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
	servers  serverChecks
	catState catalogState
	// active counts the catalog schedule, every bound scope and every
	// admitted call; lifeMu orders their Add before Shutdown's Wait.
	active       sync.WaitGroup
	lifeMu       sync.Mutex
	shutdownOnce sync.Once
	own          ownTools
	// work is held by a job that changes ToolsDir, against another server's.
	work *serverlock.Lock
	// named are the tools the running job names. What they depend on is not among
	// them. Only the job worker reads and writes it.
	named []string
	// noAnswer says that GitHub did not say who built a file in the running job, so
	// the job does not wait for it again where nothing hangs on the answer.
	noAnswer bool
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

// newEngineClient builds the engine's outbound HTTP client. Downloads and
// version checks go to registry-defined URLs, so one URL policy judges each
// redirect hop and each request. Refusal lines go to log; nil is slog.Default.
func newEngineClient(proxy func(*http.Request) (*url.URL, error), log *slog.Logger) *http.Client {
	policy := ssrf.NewURLPolicy().WithLogger(log)
	leaf := ssrf.SafeRoundTripper(ssrf.WithAllowedPorts(443), ssrf.WithProxy(proxy),
		ssrf.WithLogger(log), ssrf.WithURLPolicy(policy))
	return engineClientOver(leaf, policy)
}

// engineClientOver assembles the engine client over leaf, the transport that
// sends each request.
func engineClientOver(leaf http.RoundTripper, policy ssrf.URLPolicy) *http.Client {
	return &http.Client{
		Transport:     leaf,
		CheckRedirect: policy.RedirectPolicy(nil),
		// Per-attempt bound: retry loops (httpclient.GetBytes / httpclient.Do) sit
		// OUTSIDE client.Do, so this caps one attempt, not the sequence.
		Timeout: 15 * time.Minute,
	}
}

// validRoot refuses a relative dir, since filesafe writes by full paths only. It
// refuses "..", since the root check resolves it after a symlink while every managed
// path is Join-cleaned, so the two would judge and write different directories.
func validRoot(name, dir string) error {
	switch {
	case !filepath.IsAbs(dir):
		return fmt.Errorf("%w: %s must be an absolute path", ErrConfig, name)
	case slices.Contains(strings.Split(dir, "/"), ".."):
		return fmt.Errorf("%w: %s %q must not contain a \"..\" component", ErrConfig, name, dir)
	}
	return nil
}

// validate checks the fields New refuses before it touches the disk.
func (cfg *Config) validate() error {
	if cfg.ConfigDir == "" || cfg.ToolsDir == "" {
		return fmt.Errorf("%w: ConfigDir and ToolsDir are required", ErrConfig)
	}
	for _, f := range []struct{ name, dir string }{{"ConfigDir", cfg.ConfigDir}, {"ToolsDir", cfg.ToolsDir}} {
		if err := validRoot(f.name, f.dir); err != nil {
			return err
		}
	}
	for i, b := range cfg.System {
		if !validToolName(b) {
			return fmt.Errorf("%w: System[%d] is not a binary name, which is %s", ErrConfig, i, toolNameGrammar)
		}
	}
	for i, name := range cfg.InstallerEnv {
		if name == "" || strings.ContainsAny(name, "=\x00") {
			return fmt.Errorf("%w: InstallerEnv[%d] is not a variable's name", ErrConfig, i)
		}
	}
	for name, t := range cfg.Own {
		if err := t.check(name); err != nil {
			return fmt.Errorf("%w: Own[%q]: %w", ErrConfig, name, err)
		}
	}
	return nil
}

// logger is Logger, or slog.Default() at the moment of each line.
func (cfg *Config) logger() *slog.Logger {
	log := cfg.Logger
	if log == nil {
		log, _ = heldlog.New(nil)
	}
	return log
}

// New constructs and starts an Engine: initializes the manifest files
// (seeding when absent), refuses a ConfigDir that fails a probe write, and
// launches the job worker.
//
// Over a tools.json it refuses, one with another schema version included, it
// starts all the same, logs an error and changes nothing until the file is
// repaired: ManifestProblem says what is wrong.
//
// A managed directory that is no directory or leads outside ToolsDir refuses
// construction with ErrRootIntegrity. New logs one warning for ConfigDir and
// one for the tools tree when another account can write there, and goes on.
func New(cfg *Config) (*Engine, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	log := cfg.logger()
	// Before newStore and the managed-tree creation, so nothing is written
	// through an unfit root; before newJobQueue, whose worker an error returned
	// afterwards would leak.
	if err := verifyRoots(log, cfg.ConfigDir, cfg.ToolsDir); err != nil {
		return nil, fmt.Errorf("toolbelt: %w", err)
	}
	work := serverlock.New(log, filepath.Join(cfg.ToolsDir, workLockFile))
	// Before the first write of a list: on a full disk, this can be what makes room
	// for it. A folder that is not there yet has nothing to sweep.
	if _, err := os.Stat(cfg.ToolsDir); err == nil {
		work.CleanUp(func() { sweepDownloads(cfg.ToolsDir, log) })
	}
	st := newStore(cfg.ConfigDir, cfg.Seed, log)
	listErr := st.initFiles()
	if listErr != nil && !st.awaitsRepair(listErr) {
		if errors.Is(listErr, ErrManifestInvalid) {
			return nil, fmt.Errorf("%w: Seed: %w", ErrConfig, listErr)
		}
		return nil, fmt.Errorf("toolbelt: init manifest: %w", listErr)
	}
	reach, err := verifyConfigWritable(log, cfg.ConfigDir)
	if err != nil {
		return nil, fmt.Errorf("toolbelt: %w", err)
	}
	if err := ensureManagedDirs(cfg.ToolsDir, managedDirs(cfg.ToolsDir)...); err != nil {
		return nil, fmt.Errorf("toolbelt: managed tree: %w", err)
	}
	warnOfOthers(log, cfg, reach)
	client := newEngineClient(cfg.Proxy, log)
	reads := forges{
		github: newForge(forgeapi.FamilyGitHub, cfg.GitHub, cfg.Proxy, log),
		gitlab: newForge(forgeapi.FamilyGitLab, cfg.GitLab, cfg.Proxy, log),
	}
	e := &Engine{
		store:           st,
		catalogOverlays: cfg.CatalogOverlays,
		client:          client,
		log:             log,
		configDir:       cfg.ConfigDir,
		toolsDir:        cfg.ToolsDir,
		system:          cfg.System,
		keepVersions:    cfg.KeepVersions,
		work:            work,
	}
	e.refresh.Store(newRefreshSource(clampRefresh(cfg.Refresh, log)))
	e.initLife()
	e.initCatalog(cfg)
	e.queue = newJobQueue(cfg.OnJobChanged, cfg.OnJobOutput, log, e.executeJob)
	// One index for the search corpus, the installer's name oracle and the
	// version resolver, built before both so neither holds a nil one.
	e.aptIdx = newAptIndex(log)
	e.aptIdx.life = e.life
	logAptSupport(log)
	e.aptSeen = &aptDiscovery{}
	e.versions = newVersionResolver(client, reads, e.aptIdx, log)
	e.inst = &installer{
		toolsDir: cfg.ToolsDir,
		client:   client,
		forges:   reads,
		log:      log,
		output:   func(string) {},
		aptIdx:   e.aptIdx,
		passEnv:  slices.Clone(cfg.InstallerEnv),
	}
	e.own.hold(cfg.Own, *e.inst)
	// Without the lock: it changes only a link that leads nowhere, or to the same file.
	e.inst.relink(slices.Collect(maps.Keys(cfg.Own)))
	work.CleanUp(e.own.prune)
	e.startCatalogSchedule()
	e.watchBrokenList(listErr)
	return e, nil
}

// warnOfOthers logs, once for each tree, who else can write to cfg's folders, or
// read the list by reach.
func warnOfOthers(log *slog.Logger, cfg *Config, reach *filesafe.Reach) {
	// Who can write to ConfigDir can write to a ToolsDir below it, and who can
	// write to ToolsDir to all in it, so the first line of a tree says it all.
	others := writers.Warn(log, cfg.ConfigDir, "ConfigDir", "") != ""
	if !others && reach != nil {
		log.Warn("tools.list.readable_by_others", "detail", "Another account can read tools.json, whose commands can hold a secret.", "dir", "ConfigDir", "reach", reach.String())
	}
	if !others || !pathinside.Root(cfg.ConfigDir).Contains(cfg.ToolsDir) {
		for _, dir := range append([]string{cfg.ToolsDir}, managedDirs(cfg.ToolsDir)...) {
			if writers.Warn(log, dir, managedName(pathinside.Root(cfg.ToolsDir), dir), "") != "" {
				break
			}
		}
	}
}

// Shutdown stops admitting jobs, Inventory and SearchWithCounts calls and
// manifest changes, and cancels the refresh schedule, an apt index refresh, the
// job worker (its jobs get CancelCause CancelShutdown) and in-flight probes and
// apt reads. It returns nil once they, the admitted part of each call under way
// and the delivery of every job view queued so far to OnJobChanged are done. If
// ctx ends first, it SIGKILLs each command's process group and returns
// ctx.Err(); inside apt's 2-minute grace that may leave dpkg interrupted
// (ErrDpkgInterrupted). A later call waits likewise.
func (e *Engine) Shutdown(ctx context.Context) error {
	e.shutdownOnce.Do(func() {
		// Under lifeMu, so no callback of a stopped job's view is admitted
		// between the queue's stop and the end of life.
		e.lifeMu.Lock()
		e.queue.stop()
		e.aptIdx.stop()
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

// admit registers a call until done is called, so Shutdown waits for it, and
// returns ErrShuttingDown once Shutdown has begun. A call takes it before its
// first store read: a read before it is neither refused nor waited for.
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
			"tool catalog.",
		},
		Tools: map[string]Tool{
			"gopls":                      {Disabled: true},
			"typescript-language-server": {Disabled: true},
			"pyright":                    {Disabled: true},
			"rust-analyzer":              {Disabled: true},
		},
	}
}
