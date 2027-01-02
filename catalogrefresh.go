package toolbelt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/ssrf/v2"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// CatalogRefresh configures the runtime catalog refresh: the engine fetches
// a published compiled catalog, checks it and swaps it in, so catalog
// freshness does not wait for an image rebuild. A failed fetch, parse,
// overlay or check fails the refresh job and keeps the live catalog;
// docs/catalog.md, Runtime refresh, has the full rules.
type CatalogRefresh struct {
	// URL of the published compiled catalog (e.g. a GitHub release's
	// latest-download URL). Fetched with the engine's hardened HTTP
	// client: SSRF-validated on every hop, HTTPS on 443 only.
	URL string
	// Require lists tool names or aliases a fetched catalog must
	// resolve, after the overlays, before it replaces the current one;
	// cmd/toolcatalog verify -require runs the same name check. Empty
	// skips the name check (the entry floor still applies).
	Require []string
	// Interval between background refreshes. Positive starts the
	// engine-owned schedule (one refresh per interval, with jitter;
	// deliberately no fire-on-start — consumers trigger the boot
	// fetch via RefreshCatalog once their boot work is enqueued), and
	// New holds it to [MinCatalogRefresh, MaxCatalogRefresh]. Zero or
	// negative disables the schedule while keeping on-demand refresh
	// (RefreshCatalog / the httpapi route) available.
	Interval time.Duration
}

// DefaultCatalogURL is the published compiled catalog's stable
// latest-download URL (the cplieger/tool-catalog release artifact).
// The consumer contract lives here so every app defaults to the same
// publisher and a publisher move is a one-line change; apps expose an
// env override for forks and mirrors.
const DefaultCatalogURL = "https://github.com/cplieger/tool-catalog/releases/latest/download/tool-catalog.json"

// Canonical catalog refresh cadence policy, shared by every consumer.
// The published artifact moves at most a few times per day, so the
// default matches that cadence and the floor keeps an interval typo
// from hammering the publisher; the ceiling keeps a fat-fingered unit
// from silently freezing refreshes for months.
const (
	DefaultCatalogRefresh = 24 * time.Hour
	MinCatalogRefresh     = time.Hour
	MaxCatalogRefresh     = 30 * 24 * time.Hour
)

// clampRefresh returns a copy of r with a positive Interval held to
// [MinCatalogRefresh, MaxCatalogRefresh], and warns when it moved one; zero or
// negative stays as given, which disables the schedule.
func clampRefresh(r *CatalogRefresh, log *slog.Logger) *CatalogRefresh {
	if r == nil {
		return nil
	}
	c := *r
	if c.Interval > 0 {
		c.Interval = min(max(c.Interval, MinCatalogRefresh), MaxCatalogRefresh)
		if c.Interval != r.Interval {
			log.Warn("tools.catalog.interval_moved", "detail", "The time between two updates of the list of tools is outside its range, so the nearest one allowed is used.",
				"given", r.Interval, "used", c.Interval)
		}
	}
	return &c
}

// refreshSource is a CatalogRefresh whose URL is never shown whole. It is replaced and
// never changed.
type refreshSource struct {
	url     weburl.URL
	require []string
	every   time.Duration
}

func newRefreshSource(r *CatalogRefresh) *refreshSource {
	if r == nil {
		return nil
	}
	return &refreshSource{url: weburl.New(r.URL), require: r.Require, every: r.Interval}
}

// Catalog sources reported by CatalogInfo.
const (
	CatalogSourceNone   = "none"   // the baked file had no entries; no cache or download taken
	CatalogSourceBaked  = "baked"  // Config.CatalogPath (image-baked)
	CatalogSourceCached = "cached" // the refresh cache, loaded at start
	CatalogSourceRemote = "remote" // a download taken in this process
)

// cachedCatalogName is the on-disk name of the refresh cache,
// engine-owned, under ConfigDir beside tools.json.
const cachedCatalogName = "tool-catalog.cached.json"

// maxCatalogBytes bounds a fetched catalog document. The compiled
// catalog runs ~1 MB; anything past this is a broken or hostile URL.
const maxCatalogBytes = 16 << 20

// catalogFetchBudget bounds one refresh fetch (all attempts included)
// so the shared job worker is never held hostage by a slow endpoint.
const catalogFetchBudget = 2 * time.Minute

// minCatalogEntries is the structural floor for a fetched catalog: a
// document with implausibly few entries (a truncated body, an error
// page that parsed as JSON, a gutted registry) must not replace a
// working catalog. Mirrors cmd/toolcatalog's compile-time invariant.
const minCatalogEntries = 400

// catalogState tracks refresh provenance for CatalogInfo, guarded by
// its own mutex (written by the job worker, read by any API caller).
type catalogState struct {
	fetchedAt time.Time
	source    string
	lastError string
	// accepted is the SHA-256 of the raw fetched document the live catalog
	// was prepared from, zero while the baked catalog serves or an overlay
	// was left out, so the next refresh reads a repaired one.
	accepted [sha256.Size]byte
	mu       sync.Mutex
}

func (s *catalogState) set(fn func(*catalogState)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

// initCatalog loads the boot catalog. Candidates: the image-baked file
// (tolerant load, no floor: boot must not brick) and, with Refresh
// configured, the refresh cache (full acceptance pipeline). The baked file
// wins only when strictly newer (bakedIsNewer), so an upgraded image is not
// downgraded by a stale cache; a tie goes to the cache. A corrupt cache or a
// failed pipeline falls back to baked rather than failing the boot.
func (e *Engine) initCatalog(cfg *Config) {
	baked := loadCatalog(cfg.CatalogPath, e.log)
	if cfg.Refresh != nil {
		if cached, accepted := e.cachedCatalog(baked); cached != nil {
			e.catalog.Store(cached)
			e.catState.set(func(s *catalogState) { s.source, s.accepted = CatalogSourceCached, accepted })
			return
		}
	}
	source := CatalogSourceBaked
	if len(baked.Entries) == 0 {
		source = CatalogSourceNone
	}
	chosen, _ := e.overlaidCopy(baked, false)
	e.catalog.Store(chosen)
	e.catState.set(func(s *catalogState) { s.source = source })
}

// cachedCatalog is the refresh cache prepared for use, nil when there is none,
// baked is newer or the cache cannot be used, with what catalogState.accepted
// then holds.
func (e *Engine) cachedCatalog(baked *Catalog) (prepared *Catalog, digest [sha256.Size]byte) {
	raw, cached, err := readCachedCatalog(e.cachedCatalogPath())
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, digest
	case err != nil:
		e.log.Warn("tools.catalog_cache.unusable", "detail", "The saved list of tools cannot be read, so the one that comes with this app is used.", "reason", err)
		return nil, digest
	case bakedIsNewer(baked.Generated, cached.Generated):
		e.log.Info("tools.catalog_cache.outdated", "detail", "The list of tools that comes with this app is newer than the saved one, and is used.",
			"baked_generated", catalogStamp(baked.Generated), "cached_generated", catalogStamp(cached.Generated))
		return nil, digest
	}
	prepared, digest, err = e.prepareCatalog(cached, raw)
	if err != nil {
		e.log.Warn("tools.catalog_cache.unusable", "detail", "The saved list of tools cannot be used, so the one that comes with this app is used.", "reason", err)
		return nil, digest
	}
	e.log.Info("tools.catalog_cache.loaded", "detail", "The saved list of tools is loaded.",
		"entries", len(prepared.Entries), "refs", prepared.Refs, "commits", prepared.Commits)
	prepared.tellSkipped(e.log)
	return prepared, digest
}

// readCachedCatalog reads and parses the refresh cache, returning its raw
// bytes too.
func readCachedCatalog(path string) ([]byte, *Catalog, error) {
	raw, err := readCatalogDoc(path)
	if err != nil {
		return nil, nil, err
	}
	c, err := parseCatalog(raw)
	return raw, c, err
}

// cachedCatalogPath is the engine-owned cache file for fetched catalogs.
func (e *Engine) cachedCatalogPath() string {
	return filepath.Join(e.configDir, cachedCatalogName)
}

// prepareCatalog runs the acceptance pipeline on a parsed catalog and
// returns the prepared result: the structural entry floor and
// VerifyPublished on the RAW document (before overlays, so consumer patches
// can neither mask a gutted publisher artifact nor be refused for their own
// scripts), then the consumer overlays applied to a COPY, then the
// consumer's required-name verification. c itself is never modified, and the copy drops c's
// essential marks: only the app's own baked catalog and overlays declare one.
// accepted is raw's digest for catalogState, raw being c's document.
func (e *Engine) prepareCatalog(c *Catalog, raw []byte) (prepared *Catalog, accepted [sha256.Size]byte, err error) {
	if len(c.Entries) < minCatalogEntries {
		return nil, accepted, fmt.Errorf("catalog has %d entries, below the floor of %d", len(c.Entries), minCatalogEntries)
	}
	if err := VerifyPublished(c); err != nil {
		return nil, accepted, err
	}
	prepared, whole := e.overlaidCopy(c, true)
	if r := e.refresh.Load(); r != nil {
		if errs := verifyRequired(prepared, r.require); len(errs) > 0 {
			return nil, accepted, fmt.Errorf("required tools unresolved: %w", errors.Join(errs...))
		}
	}
	if whole {
		accepted = sha256.Sum256(raw)
	}
	return prepared, accepted, nil
}

// overlaidCopy applies the consumer's overlay files, in order, to a
// copied catalog; the input is never mutated. Each file counts whole or not at
// all, and one that does not is left out with an Error line: whether a file is
// good depends on no catalog, so refusing the catalog for it would only take
// away the other files and every later refresh. A source-less DISPLAY patch
// naming a vanished tool is skipped by itself, with a warning. whole reports
// that no file was left out.
func (e *Engine) overlaidCopy(c *Catalog, dropEssential bool) (cp *Catalog, whole bool) {
	// The whole struct, so that no field is lost on a load or a refresh.
	dup := *c
	cp = &dup
	cp.Entries, cp.Unavailable = maps.Clone(c.Entries), maps.Clone(c.Unavailable)
	if dropEssential {
		for _, entries := range []map[string]CatalogEntry{cp.Entries, cp.Unavailable} {
			for n := range entries {
				ce := entries[n]
				ce.Essential = false
				entries[n] = ce
			}
		}
	}
	whole = true
	for _, path := range e.catalogOverlays {
		if err := e.applyOverlayFile(cp, path); err != nil {
			whole = false
			e.log.Error("tools.overlay.left_out", "detail", "A file of this app that adds to the list of tools could not be used and is left out.", "overlay", filepath.Base(path), "reason", err)
		}
	}
	cp.aliases = buildAliasIndex(cp.Entries)
	return cp, whole
}

// readOverlayDoc loads one overlay file. Its errors name no server path.
func readOverlayDoc(path string) (overlayDoc, error) {
	data, err := readCatalogDoc(path)
	if err != nil {
		return overlayDoc{}, err
	}
	return decodeOverlay(data)
}

func (e *Engine) applyOverlayFile(cp *Catalog, path string) error {
	ov, err := readOverlayDoc(path)
	if err != nil {
		return err
	}
	// Before the drop, which would hide a mistake in a patch it takes out.
	if err := validateEntryMap("entries", ov.Entries, false); err != nil {
		return err
	}
	e.dropUnknownPatches(cp, ov, path)
	return applyOverlayDoc(cp, ov, nil)
}

// dropUnknownPatches removes the display patches naming a tool this
// catalog does not carry, and a held version the catalog's source of the tool
// does not have, warning once per drop. A patch WITH a source
// defines its own entry and is never unknown.
//
// A display patch may target either map: an unavailable entry's
// description is what a consumer shows beside its reason.
func (e *Engine) dropUnknownPatches(cp *Catalog, ov overlayDoc, path string) {
	for name := range ov.Entries {
		if ov.Entries[name].Source != "" {
			continue
		}
		entry, installable := cp.Entries[name]
		_, unavailable := cp.Unavailable[name]
		if !installable && !unavailable {
			e.log.Warn("tools.overlay.tool_unknown", "detail", "A file of this app describes a tool that the list does not have, and the entry is left out.", "overlay", filepath.Base(path), "tool", name)
			delete(ov.Entries, name)
			continue
		}
		// The published list may have moved the tool to a source with versions of
		// another form, which is no mistake of the file.
		if patch := ov.Entries[name]; installable && patch.Version != "" && !validVersion(entry.Source, patch.Version) {
			e.log.Warn("tools.overlay.version_ignored", "detail", "A file of this app holds a tool at a version of a form that its source does not use, so the tool is not held.", "overlay", filepath.Base(path), "tool", name)
			patch.Version = ""
			ov.Entries[name] = patch
		}
	}
}

// RefreshCatalog enqueues a catalog-refresh job (docs/catalog.md,
// Runtime refresh).
// Returns ErrRefreshNotConfigured when Config.Refresh is nil. The
// returned job is observable like any other (jobs API, callbacks);
// Wait on it to gate on completion.
func (e *Engine) RefreshCatalog() (*Job, error) {
	if e.refresh.Load() == nil {
		return nil, ErrRefreshNotConfigured
	}
	return e.queue.Enqueue(JobKindCatalogRefresh, nil)
}

// SetRefresh gives a running engine another URL and Interval of its
// [CatalogRefresh], by the rules of these fields; Require stays. The next fetch asks
// the new address, so call RefreshCatalog not to wait for the schedule. A fetch under
// way ends as it began, and a new interval counts from now.
//
// It returns ErrRefreshNotConfigured on an engine constructed without Config.Refresh,
// ErrShuttingDown once Shutdown has begun, and ErrConfig, changing nothing, for a URL
// that is not HTTPS on 443 with a public host. What the host's name leads to is judged
// at the fetch.
func (e *Engine) SetRefresh(rawURL string, interval time.Duration) error {
	done, err := e.admit()
	if err != nil {
		return err
	}
	defer done()
	if e.refresh.Load() == nil {
		return ErrRefreshNotConfigured
	}
	if err := CheckCatalogURL(rawURL); err != nil {
		return err
	}
	next := newRefreshSource(clampRefresh(&CatalogRefresh{URL: rawURL, Interval: interval}, e.log))
	e.refreshMu.Lock()
	defer e.refreshMu.Unlock()
	old := e.refresh.Load()
	next.require = old.require
	e.refresh.Store(next)
	if next.every != old.every {
		e.startCatalogSchedule()
	}
	return nil
}

// CheckCatalogURL is SetRefresh's check of its URL, for a settings page that refuses one
// before it saves it: nil for HTTPS on 443 with a public host, else ErrConfig, whose text
// holds nothing of a path or a password. It looks up no name, so a fetch can still refuse
// what the host's name leads to.
func CheckCatalogURL(rawURL string) error {
	if err := ssrf.ValidateURL(rawURL); err != nil {
		return fmt.Errorf("%w: the catalog's address: %s", ErrConfig, err.Error())
	}
	if u, err := url.Parse(rawURL); err != nil || u.Port() != "" && u.Port() != "443" {
		return fmt.Errorf("%w: the catalog's address: only port 443 is allowed", ErrConfig)
	}
	return nil
}

// ErrRefreshNotConfigured marks RefreshCatalog and SetRefresh on an engine
// constructed without Config.Refresh.
var ErrRefreshNotConfigured = errors.New("toolbelt: catalog refresh not configured")

// CatalogInfo reports the live catalog's provenance and freshness: what
// is loaded (refs, generation timestamp, entry count), where it came
// from (baked file, refresh cache, live fetch), the last refresh error,
// and whether a background schedule is set.
func (e *Engine) CatalogInfo() CatalogInfo {
	c := e.cat()
	info := CatalogInfo{
		Refs:        maps.Clone(c.Refs),
		Commits:     maps.Clone(c.Commits),
		Generated:   catalogStamp(c.Generated),
		Entries:     Count(len(c.Entries)),
		Unavailable: Count(len(c.Unavailable)),
		Skipped:     Count(len(c.tooNew())),
	}
	if r := e.refresh.Load(); r != nil {
		info.URL, info.Scheduled = r.url.Raw(), r.every > 0
	}
	e.catState.set(func(s *catalogState) {
		info.Source = s.source
		info.LastError = s.lastError
		info.FetchedAt = unixMilli(s.fetchedAt)
	})
	return info
}

// runCatalogRefresh runs one refresh job on the worker goroutine. A failed
// fetch, parse or check returns the error and keeps the live catalog; a
// left-out overlay and a failed cache write only warn. The cache holds the RAW fetched
// bytes, since the start pipeline applies the overlays again.
func (e *Engine) runCatalogRefresh(ctx context.Context, output func(string)) (err error) {
	defer func() {
		e.catState.set(func(s *catalogState) {
			if err != nil {
				s.lastError = storedError(err)
			} else {
				s.lastError = ""
			}
		})
	}()
	output("fetching the published catalog")
	body, fetched, err := e.fetchPublished(ctx)
	if err != nil {
		return err
	}
	cur := e.cat()
	digest := sha256.Sum256(body)
	var current, baked bool
	e.catState.set(func(s *catalogState) {
		current = s.accepted == digest
		baked = s.source == CatalogSourceBaked
	})
	// Current only when the live catalog came from these bytes AND the cache
	// still holds them: a cache the boot refused, or a failed cache write,
	// falls through to the full pipeline, which refuses or re-persists it.
	if cached, cerr := readCatalogDoc(e.cachedCatalogPath()); current && cerr == nil && bytes.Equal(cached, body) {
		e.catState.set(func(s *catalogState) { s.fetchedAt = time.Now() })
		if g := catalogStamp(cur.Generated); g != "" {
			output(fmt.Sprintf("already current, generated %s with %d entries", g, len(cur.Entries)))
		} else {
			output(fmt.Sprintf("already current with %d entries", len(cur.Entries)))
		}
		return nil
	}
	if baked && bakedIsNewer(cur.Generated, fetched.Generated) {
		e.catState.set(func(s *catalogState) { s.fetchedAt = time.Now() })
		output(fmt.Sprintf("kept the baked catalog, generated %s, newer than the published one", cur.Generated))
		return nil
	}
	prepared, accepted, err := e.prepareCatalog(fetched, body)
	if err != nil {
		return fmt.Errorf("rejected the fetched catalog and kept the current one: %w", err)
	}
	if accepted != digest {
		output("warning: an overlay file was left out; the engine log names it and the mistake")
	}
	e.persistCatalog(ctx, body, output)
	e.catalog.Store(prepared)
	e.catState.set(func(s *catalogState) {
		s.source = CatalogSourceRemote
		s.fetchedAt = time.Now()
		s.accepted = accepted
	})
	output(fmt.Sprintf("catalog refreshed from %d entries, refs %v, commits %v, to %d entries, refs %v, commits %v",
		len(cur.Entries), cur.Refs, cur.Commits, len(prepared.Entries), prepared.Refs, prepared.Commits))
	e.log.Info("tools.catalog.refreshed", "detail", "The list of tools is updated.",
		"entries", len(prepared.Entries), "refs", prepared.Refs, "commits", prepared.Commits, "generated", catalogStamp(prepared.Generated))
	prepared.tellSkipped(e.log)
	return nil
}

// persistCatalog writes body as the refresh cache. A failure only warns: it
// costs restart persistence, and a later refresh that passes writes it again,
// since the one over the same bytes misses a cache that differs.
func (e *Engine) persistCatalog(ctx context.Context, body []byte, output func(string)) {
	durable, err := atomicWrite(ctx, e.cachedCatalogPath(), body)
	switch {
	case err != nil:
		e.log.Warn("tools.catalog_cache.not_saved", "detail", "The new list of tools is used, but it could not be saved for the next start.", "path", cachedCatalogName, "reason", err)
		output("warning: refresh cache not persisted: " + err.Error())
	case !durable:
		e.log.Warn("tools.catalog_cache.not_durable", "detail", "The new list of tools is saved, but the disk did not confirm it.", "path", cachedCatalogName, "reason", errNotDurable)
	}
}

// fetchPublished fetches, parses and runs VerifyPublished on the published
// catalog. The check runs before any currency check, so a refused document
// never reads as current.
func (e *Engine) fetchPublished(ctx context.Context) ([]byte, *Catalog, error) {
	// Own deadline, far under jobTimeout: the refresh runs on the SAME
	// single-flight worker as installs, so a slow-drip response must not
	// monopolize the queue. Two minutes is generous for a ~1 MB document.
	fetchCtx, cancel := context.WithTimeout(ctx, catalogFetchBudget)
	defer cancel()
	body, err := httpclient.GetBytes(fetchCtx, e.client, e.refresh.Load().url.Raw(),
		httpclient.WithMaxAttempts(3), httpclient.WithMaxBodyBytes(maxCatalogBytes),
		httpclient.WithLabel("catalog refresh"), httpclient.WithLogger(e.log))
	if err != nil {
		return nil, nil, requestError("fetch catalog", err)
	}
	fetched, err := parseCatalog(body)
	if err != nil {
		return nil, nil, fmt.Errorf("parse catalog: %w", err)
	}
	if err := VerifyPublished(fetched); err != nil {
		return nil, nil, fmt.Errorf("rejected the fetched catalog and kept the current one: %w", err)
	}
	return body, fetched, nil
}

// bakedIsNewer reports whether the baked catalog's stamp is a later instant
// than the other's (the cache at start, the download in a refresh). A stamp
// that does not parse loses to one that does.
func bakedIsNewer(baked, cached string) bool {
	b, berr := time.Parse(time.RFC3339, baked)
	c, cerr := time.Parse(time.RFC3339, cached)
	return berr == nil && (cerr != nil || b.After(c))
}

// catalogStamp is a catalog's generated stamp as toolbelt shows it: the
// document's text when it parses as RFC 3339, else "".
func catalogStamp(s string) string {
	if _, err := time.Parse(time.RFC3339, s); err != nil {
		return ""
	}
	return s
}

// startCatalogSchedule launches the loop for CatalogRefresh.Interval
// (see its field doc for the no-fire-on-start contract). Starting
// inside New, an immediate enqueue would land AHEAD of the consumer's
// boot-critical jobs on the single-flight queue (web-terminal-kiro
// gates session creation on its boot reconcile) — the reason that
// contract exists. The loop only ENQUEUES; Shutdown stops and waits for it.
//
// It takes the place of the schedule that runs. The caller holds refreshMu, or is New.
func (e *Engine) startCatalogSchedule() {
	if e.endSchedule != nil {
		e.endSchedule()
		e.endSchedule = nil
	}
	r := e.refresh.Load()
	if r == nil || r.every <= 0 {
		return
	}
	ctx, end := context.WithCancel(e.life)
	e.endSchedule = end
	e.active.Go(func() {
		scheduler.RunLoop(ctx, func(context.Context) {
			if _, err := e.RefreshCatalog(); err != nil {
				e.log.Warn("tools.catalog.refresh_not_queued", "detail", "The regular update of the list of tools could not start.", "reason", err)
			}
		}, scheduler.LoopOptions{
			Cadence: scheduler.Scheduled(r.every),
			Last:    time.Now(),
			Jitter:  0.1,
		})
	})
}
