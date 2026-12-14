package toolbelt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/scheduler/v3"
)

// CatalogRefresh configures the runtime catalog refresh: the engine
// periodically fetches a published compiled catalog, verifies it, and
// swaps it in atomically. The catalog is DATA on a daily upstream
// cadence; refreshing it at runtime decouples catalog freshness from
// consumer image rebuilds. The last good catalog always stands: a
// failed fetch, parse, overlay, or verify fails the refresh job and
// changes nothing.
type CatalogRefresh struct {
	// URL of the published compiled catalog (e.g. a GitHub release's
	// latest-download URL). Fetched with the engine's hardened HTTP
	// client: SSRF-validated on every hop, HTTPS on 443 only.
	URL string
	// Require lists tool names a fetched catalog must resolve (the
	// same offline checks as cmd/toolcatalog verify) before it
	// replaces the current one. The consumer's required set; empty
	// skips the name check (the structural floor still applies).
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
// [MinCatalogRefresh, MaxCatalogRefresh]; zero or negative stays as given,
// which disables the schedule.
func clampRefresh(r *CatalogRefresh) *CatalogRefresh {
	if r == nil {
		return nil
	}
	c := *r
	if c.Interval > 0 {
		c.Interval = min(max(c.Interval, MinCatalogRefresh), MaxCatalogRefresh)
	}
	return &c
}

// Catalog sources reported by CatalogInfo.
const (
	CatalogSourceNone   = "none"   // no catalog available (degraded)
	CatalogSourceBaked  = "baked"  // Config.CatalogPath (image-baked)
	CatalogSourceCached = "cached" // last fetched copy, reloaded from ConfigDir
	CatalogSourceRemote = "remote" // fetched this process lifetime
)

// cachedCatalogName is the on-disk name of the last fetched catalog,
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
	// was prepared from, zero while the baked catalog serves.
	accepted [sha256.Size]byte
	mu       sync.Mutex
}

func (s *catalogState) set(fn func(*catalogState)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

// initCatalog loads the boot catalog. Candidates: the image-baked file
// (tolerant load, lenient overlay application, no floor — boot must not
// brick) and, with Refresh configured, the cached copy of the last
// successful refresh (full acceptance pipeline). NEWEST WINS by the
// Generated stamp's parsed instant (bakedIsNewer), so a
// freshly upgraded image whose baked catalog is newer than a stale
// cache is not downgraded at boot. Cache corruption or a failed
// pipeline falls back to baked rather than failing the boot.
func (e *Engine) initCatalog(cfg *Config) {
	baked := loadCatalog(cfg.CatalogPath, e.log)
	chosen := baked
	if overlaid, err := e.overlaidCopy(baked, false); err == nil {
		chosen = overlaid
	} else {
		// Transactional degrade: the ORIGINAL baked catalog, never a
		// partially patched one.
		e.log.Error("toolbelt: catalog overlays not applied", "error", err)
	}
	source := CatalogSourceBaked
	if len(baked.Entries) == 0 {
		source = CatalogSourceNone
	}
	var accepted [sha256.Size]byte
	if cfg.Refresh != nil {
		if raw, cached, err := readCachedCatalog(e.cachedCatalogPath()); err == nil {
			switch {
			case bakedIsNewer(baked.Generated, cached.Generated):
				e.log.Info("toolbelt: baked catalog newer than refresh cache, using baked",
					"baked_generated", catalogStamp(baked.Generated), "cached_generated", catalogStamp(cached.Generated))
			default:
				if prepared, perr := e.prepareCatalog(cached); perr == nil {
					chosen, source, accepted = prepared, CatalogSourceCached, sha256.Sum256(raw)
					e.log.Info("toolbelt: catalog loaded from refresh cache",
						"entries", len(prepared.Entries), "refs", prepared.Refs, "commits", prepared.Commits)
				} else {
					e.log.Warn("toolbelt: refresh cache unusable, falling back to baked catalog", "error", perr)
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			e.log.Warn("toolbelt: refresh cache unreadable, falling back to baked catalog", "error", err)
		}
	}
	e.catalog.Store(chosen)
	e.catState.set(func(s *catalogState) { s.source, s.accepted = source, accepted })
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
// scripts), then the consumer overlays applied to a COPY (a failure leaves
// no partial mutation behind), then the consumer's required-name
// verification. c itself is never modified, and the copy drops c's
// essential marks: only the app's own baked catalog and overlays declare one.
func (e *Engine) prepareCatalog(c *Catalog) (*Catalog, error) {
	if len(c.Entries) < minCatalogEntries {
		return nil, fmt.Errorf("catalog has %d entries, below the floor of %d", len(c.Entries), minCatalogEntries)
	}
	if err := VerifyPublished(c); err != nil {
		return nil, err
	}
	prepared, err := e.overlaidCopy(c, true)
	if err != nil {
		return nil, err
	}
	if e.refresh != nil {
		if errs := verifyRequired(prepared, e.refresh.Require); len(errs) > 0 {
			return nil, fmt.Errorf("required tools unresolved: %w", errors.Join(errs...))
		}
	}
	return prepared, nil
}

// overlaidCopy applies the consumer's overlay files, in order, to a
// copied catalog; the input is never mutated, so a failure is
// transactional. A source-less DISPLAY patch naming a vanished tool is
// SKIPPED with a warning rather than failing the load — a cosmetic
// patch must never veto freshness. Source-bearing entries and
// definition-less aqua entries (no runtime registry checkout) stay strict.
func (e *Engine) overlaidCopy(c *Catalog, dropEssential bool) (*Catalog, error) {
	cp := &Catalog{
		Refs:      c.Refs,
		Commits:   c.Commits,
		Licenses:  c.Licenses,
		Generated: c.Generated,
		Backends:  c.Backends,
		Entries:   maps.Clone(c.Entries),
		// Carried explicitly. This copy enumerates fields rather than
		// copying the struct, so a map omitted here is silently dropped on
		// every load AND every refresh, which reads as the compiler never
		// having emitted it.
		Unavailable: maps.Clone(c.Unavailable),
	}
	if dropEssential {
		for _, entries := range []map[string]CatalogEntry{cp.Entries, cp.Unavailable} {
			for n := range entries {
				ce := entries[n]
				ce.Essential = false
				entries[n] = ce
			}
		}
	}
	for _, path := range e.catalogOverlays {
		ov, err := readOverlayDoc(path)
		if err != nil {
			return nil, err
		}
		e.dropUnknownPatches(cp, ov, path)
		if err := applyOverlayDoc(cp, ov, nil); err != nil {
			return nil, fmt.Errorf("overlay %s: %w", filepath.Base(path), err)
		}
	}
	cp.aliases = buildAliasIndex(cp.Entries)
	return cp, nil
}

// readOverlayDoc loads one overlay file, naming the file by base name in
// every error, so a malformed consumer overlay is attributable and the
// error, which reaches the boot log and CatalogInfo, names no server path.
func readOverlayDoc(path string) (overlayDoc, error) {
	data, err := readCatalogDoc(path)
	if err != nil {
		return overlayDoc{}, fmt.Errorf("overlay %s: %w", filepath.Base(path), err)
	}
	ov, err := decodeOverlay(data)
	if err != nil {
		return overlayDoc{}, fmt.Errorf("overlay %s: %w", filepath.Base(path), err)
	}
	return ov, nil
}

// dropUnknownPatches removes the display patches naming a tool this
// catalog does not carry, warning once per drop. A patch WITH a source
// defines its own entry and is never unknown. A key outside the tool-name
// grammar can name no catalog entry, so it is dropped without being echoed.
//
// A display patch may target either map: an unavailable entry's
// description is what a consumer shows beside its reason.
func (e *Engine) dropUnknownPatches(cp *Catalog, ov overlayDoc, path string) {
	for name := range ov.Entries {
		if ov.Entries[name].Source != "" {
			continue
		}
		if !validToolName(name) {
			e.log.Warn("toolbelt: overlay patches an entry whose key is not a valid tool name, skipping",
				"overlay", filepath.Base(path))
			delete(ov.Entries, name)
			continue
		}
		_, installable := cp.Entries[name]
		_, unavailable := cp.Unavailable[name]
		if !installable && !unavailable {
			e.log.Warn("toolbelt: overlay patches unknown tool, skipping", "overlay", filepath.Base(path), "tool", name)
			delete(ov.Entries, name)
		}
	}
}

// RefreshCatalog enqueues a catalog-refresh job: fetch the published
// catalog, verify it, persist it to the refresh cache, and swap it in.
// Returns ErrRefreshNotConfigured when Config.Refresh is nil. The
// returned job is observable like any other (jobs API, callbacks);
// Wait on it to gate on completion.
func (e *Engine) RefreshCatalog() (*Job, error) {
	if e.refresh == nil {
		return nil, ErrRefreshNotConfigured
	}
	return e.queue.Enqueue(JobKindCatalogRefresh, nil)
}

// ErrRefreshNotConfigured marks RefreshCatalog on an engine constructed
// without Config.Refresh.
var ErrRefreshNotConfigured = errors.New("catalog refresh not configured")

// CatalogInfo reports the live catalog's provenance and freshness: what
// is loaded (refs, generation timestamp, entry count), where it came
// from (baked file, refresh cache, live fetch), the last refresh error,
// and whether the background schedule is running.
func (e *Engine) CatalogInfo() CatalogInfo {
	c := e.cat()
	info := CatalogInfo{
		Refs:        maps.Clone(c.Refs),
		Commits:     maps.Clone(c.Commits),
		Generated:   catalogStamp(c.Generated),
		Entries:     Count(len(c.Entries)),
		Unavailable: Count(len(c.Unavailable)),
		Scheduled:   e.refresh != nil && e.refresh.Interval > 0,
	}
	if e.refresh != nil {
		info.URL = e.refreshURL.Raw()
	}
	e.catState.set(func(s *catalogState) {
		info.Source = s.source
		info.LastError = s.lastError
		info.FetchedAt = unixMilli(s.fetchedAt)
	})
	return info
}

// runCatalogRefresh executes one catalog-refresh job on the worker
// goroutine: fetch, parse, prepare (overlays + verify), persist the RAW
// fetched bytes to the refresh cache (the load pipeline re-applies
// overlays, so the cache stays a faithful copy of the published
// artifact), and swap the prepared catalog in. Any failure leaves the
// current catalog untouched and records the error for CatalogInfo.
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
	prepared, err := e.prepareCatalog(fetched)
	if err != nil {
		return fmt.Errorf("rejected the fetched catalog and kept the current one: %w", err)
	}
	if _, err := filesafe.WriteFile(ctx, e.cachedCatalogPath(), body,
		filesafe.WithMode(engineFileMode), filesafe.WithMkdirMode(engineDirMode)); err != nil {
		// The prepared catalog is good; a cache-write failure only costs
		// restart persistence, and the next refresh repairs it (the
		// content short-circuit above misses on a divergent cache).
		// Swap anyway, but surface it.
		e.log.Warn("toolbelt: refresh cache not persisted", "path", cachedCatalogName, "error", err)
		output("warning: refresh cache not persisted: " + err.Error())
	}
	e.catalog.Store(prepared)
	e.catState.set(func(s *catalogState) {
		s.source = CatalogSourceRemote
		s.fetchedAt = time.Now()
		s.accepted = digest
	})
	output(fmt.Sprintf("catalog refreshed from %d entries, refs %v, commits %v, to %d entries, refs %v, commits %v",
		len(cur.Entries), cur.Refs, cur.Commits, len(prepared.Entries), prepared.Refs, prepared.Commits))
	e.log.Info("toolbelt: catalog refreshed",
		"entries", len(prepared.Entries), "refs", prepared.Refs, "commits", prepared.Commits, "generated", catalogStamp(prepared.Generated))
	return nil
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
	body, err := httpclient.GetBytes(fetchCtx, e.client, e.refreshURL.Raw(),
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
// than the cached one's. A stamp that does not parse loses to one that does.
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
func (e *Engine) startCatalogSchedule() {
	if e.refresh == nil || e.refresh.Interval <= 0 {
		return
	}
	e.active.Go(func() {
		scheduler.RunLoop(e.life, func(context.Context) {
			if _, err := e.RefreshCatalog(); err != nil {
				e.log.Warn("toolbelt: scheduled catalog refresh not enqueued", "error", err)
			}
		}, scheduler.LoopOptions{
			Cadence: scheduler.Scheduled(e.refresh.Interval),
			Last:    time.Now(),
			Jitter:  0.1,
		})
	})
}
