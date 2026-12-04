package toolbelt

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// aptIndex is the searchable Debian package list, and it is also the
// name oracle the install gate consults (see installer.aptKnownName).
//
// Built from apt's OWN index (apt-cache dumpavail, 68,799 packages on
// Debian trixie, 4.6 MB parsed) rather than a shipped artifact, since a
// baked list would still need a build+refresh+staleness story to match
// what apt already maintains. Per-keystroke apt-cache search measured
// 0.48-0.53s, so the list is parsed once and searched in memory instead.
//
// The refresh is LAZY: nothing fetches until something asks for apt
// results, since the headless consumer may never search at all. The
// install path is unaffected — apt-get runs its own update regardless.
//
// Deliberately NO Section-based filtering: an earlier design filtering to
// "tool-shaped" sections dropped python3 and libc6-dev along with most of
// the database/php/ruby/java/rust packages. Ranking plus a result cap
// keeps the list usable instead; see rankAptNames.
type aptIndex struct {
	log   *slog.Logger
	names map[string]string // package name -> short description
	// cancelRefresh stops the background refresh in flight; nil when none is.
	cancelRefresh context.CancelFunc
	// updateErr is the outcome of the one refresh updateOnce guards.
	updateErr error
	fetched   time.Time
	// nonce scopes the background refresh's runs to the owning engine.
	nonce string

	mu         sync.RWMutex
	refreshing sync.WaitGroup
	// updateOnce guards the one `apt-get update` this process runs. Both
	// the search corpus and the install path need an index on disk, and
	// both images ship without one.
	updateOnce sync.Once
	loading    bool
	closed     bool
	// diskRead records the one read of the list already on disk that a host
	// where apt cannot install gets: no apt-get update can refresh it there.
	diskRead bool
}

// aptIndexTTL is how long a parsed index is considered current. It
// matches the catalog's own default refresh cadence: both answer "what
// can I install today", and a package list a day old is the same
// staleness a user already accepts from the catalog.
const aptIndexTTL = 24 * time.Hour

// aptUpdateBudget bounds the index refresh. A cold update measured 1.2s
// on a healthy mirror; the budget is generous because a slow mirror
// should delay a search result, not fail it.
const aptUpdateBudget = 3 * time.Minute

// aptListsDir is where apt stores the package indexes it downloads.
const aptListsDir = "/var/lib/apt/lists"

// ensureLists runs `apt-get update` at most once per process, only when
// no index is on disk. Required, not an optimisation: both consumer
// images delete /var/lib/apt/lists at build time, and `apt-get install`
// does not refresh it itself, so the first install in a fresh container
// would fail "Unable to locate package" for one that plainly exists.
// Does not re-run on a merely stale index — that fails as a clear
// install error instead of costing a network round trip per converge.
func (a *aptIndex) ensureLists(ctx context.Context) error {
	if a == nil {
		return nil
	}
	if err := aptUnavailable(); err != nil {
		return err
	}
	a.updateOnce.Do(func() {
		if aptListsOnDisk() {
			return
		}
		uctx, cancel := context.WithTimeout(ctx, aptUpdateBudget)
		defer cancel()
		cmd, err := systemCommand(uctx, "apt-get", "-qq", "update")
		if err != nil {
			a.updateErr = err
			return
		}
		cmd.Env = aptEnv()
		a.updateErr = runTail(uctx, cmd, "apt-get update")
	})
	return a.updateErr
}

// aptListsOnDisk reports whether aptListsDir holds a package index file.
// The directory survives with only its `partial`/`auxfiles` subdirectories
// after a cleanup, which is not an index.
func aptListsOnDisk() bool {
	entries, err := os.ReadDir(aptListsDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() {
			return true
		}
	}
	return false
}

func newAptIndex(log *slog.Logger, nonce string) *aptIndex {
	if log == nil {
		log = slog.Default()
	}
	return &aptIndex{log: log, nonce: nonce}
}

// ready reports whether a parsed index is available to consult. The
// install gate reads this to decide whether it can verify a name at all
// (see installer.aptKnownName).
func (a *aptIndex) ready() bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return len(a.names) > 0
}

// has reports whether pkg is a literal package name in the index.
func (a *aptIndex) has(pkg string) bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	_, ok := a.names[pkg]
	return ok
}

// stale reports whether the index needs a refresh: never loaded, or
// older than the TTL.
func (a *aptIndex) stale() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return len(a.names) == 0 || time.Since(a.fetched) > aptIndexTTL
}

// Search ranks the package list against a query.
//
// It returns (nil, 0, false) when no index is available, which a consumer
// must render as "apt search is unavailable" rather than as an empty
// result: those two answers look identical and mean opposite things, and
// conflating them is how the original catalog bug hid for as long as it
// did.
//
// A query shorter than aptMinQuery returns nothing. With 68,799 names, a
// single character matches tens of thousands of them and every one of
// those results is noise.
func (a *aptIndex) Search(query string) (hits []AptHit, matched int, ok bool) {
	q := strings.ToLower(strings.TrimSpace(query))
	if a == nil || len(q) < aptMinQuery {
		return nil, 0, a != nil && a.ready()
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if len(a.names) == 0 {
		return nil, 0, false
	}
	hits, matched = rankAptNames(a.names, q)
	return hits, matched, true
}

// aptMinQuery is the shortest query the package corpus answers.
const aptMinQuery = 2

// aptSearchLimit caps the apt result block. It is capped independently
// of the catalog's own limit so one corpus cannot crowd the other out of
// a merged response.
const aptSearchLimit = 8

// AptHit is one package-list search result.
type AptHit struct {
	Name        string
	Description string
	// Candidate is the version apt would install, filled in by the
	// engine for the hits it returns rather than by the index (it costs
	// one apt-cache invocation per package, so it is resolved for the
	// capped result set only).
	Candidate string
}

// rankAptNames scores the package corpus with [Match] and orders it with
// [CompareRank] — the catalog's own scoring, which is what lets a
// consumer merge the two corpora into one relevance-ordered list. A
// package has no aliases, the only difference between the two corpora.
//
// The cut to aptSearchLimit sits here, not in the engine, because nothing
// downstream drops a row (aptHitsWithCandidate fills every hit it is
// given), so hits and matched already describe one population.
func rankAptNames(names map[string]string, q string) (hits []AptHit, matched int) {
	type scored struct {
		hit   AptHit
		score int
	}
	var ranked []scored
	for name, desc := range names {
		_, score := Match(name, nil, desc, q)
		if score == 0 {
			continue
		}
		ranked = append(ranked, scored{AptHit{Name: name, Description: desc}, score})
	}
	slices.SortStableFunc(ranked, func(a, b scored) int {
		return CompareRank(
			Rank{Name: a.hit.Name, Score: a.score},
			Rank{Name: b.hit.Name, Score: b.score},
		)
	})
	lim := min(len(ranked), aptSearchLimit)
	hits = make([]AptHit, 0, lim)
	for i := range ranked[:lim] {
		hits = append(hits, ranked[i].hit)
	}
	return hits, len(ranked)
}

// ensure makes the index usable as an oracle, synchronously: the lists
// on disk, and the names parsed into memory.
//
// The install path calls this rather than the lazy refresh, because its
// correctness depends on the answer. Without a parsed index,
// installer.aptKnownName falls back to refusing any name containing an
// apt expansion character, so a legitimate `docker.io` or `g++` would be
// rejected until somebody happened to run a search first. The parse costs
// one pass over ~68,800 stanzas and is well under a second.
func (a *aptIndex) ensure(ctx context.Context) error {
	if a == nil {
		return nil
	}
	if err := a.ensureLists(ctx); err != nil {
		return err
	}
	if a.ready() {
		return nil
	}
	names, err := a.load(ctx)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.names = names
	a.fetched = time.Now()
	a.log.Info("toolbelt: apt package index loaded", "packages", len(names))
	return nil
}

// knownName reports whether pkg is a literal package name apt knows,
// ensuring the index first. Must run BEFORE anything else asks apt about
// the name: a token matching no literal package is retried by apt as an
// UNANCHORED REGEX (measured, apt 3.0.3: `apt-get install -s -- 'jq.'`
// plans 1366 packages from 126 matched names, no flag disables it).
// `apt-cache policy` expands the same way — asked about `jq.` it answers
// with whichever matched package's version, which measured live pinned a
// `jq.` entry at jq's own 2.1.2-3 — so a version resolver needs this gate
// too. When no index can be loaded, the fallback refuses any name
// containing an expansion character: false NEGATIVES only.
func (a *aptIndex) knownName(ctx context.Context, pkg string) error {
	if !aptValidName(pkg) {
		return fmt.Errorf("invalid package name %q", pkg)
	}
	if a != nil {
		if err := a.ensure(ctx); err != nil {
			a.log.Warn("toolbelt: apt package index unavailable, falling back to the conservative name check", "error", err)
		}
	}
	if a == nil || !a.ready() {
		return aptFallbackAllows(pkg)
	}
	if !a.has(pkg) {
		return fmt.Errorf("%q is not a package in the index", pkg)
	}
	return nil
}

// aptFallbackAllows is the fallback knownName uses when no index can be
// loaded: refuses a name containing an apt expansion character, admits
// everything else.
func aptFallbackAllows(pkg string) error {
	if strings.ContainsAny(pkg, aptExpansionChars) {
		return fmt.Errorf("cannot verify %q against the package index, and the name contains one of %q which apt would expand as a regex", pkg, aptExpansionChars)
	}
	return nil
}

// refresh updates the package index on its own goroutine, at most one
// refresh at a time, and never after Close. Where apt cannot install it
// reads the list on disk once, so a search can still say what apt would
// offer, and never runs apt-get update.
//
// refresh returns without waiting; a caller that needs the result waits on
// a.refreshing.
func (a *aptIndex) refresh() {
	if a == nil {
		return
	}
	update := AptAvailable()
	if !update && !hasSystemBin("apt-cache") {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.loading || a.closed || !update && a.diskRead {
		return
	}
	a.diskRead = a.diskRead || !update
	ctx, cancel := context.WithCancel(runScope(context.Background(), a.nonce))
	a.loading = true
	a.cancelRefresh = cancel
	a.refreshing.Go(func() {
		defer cancel()
		names, err := a.load(ctx)
		a.finishRefresh(names, err, update)
	})
}

// finishRefresh records a background refresh's outcome. A failed refresh
// keeps whatever list is already parsed: stale rather than none, the same
// keep-last-good posture the catalog refresh takes. A failed disk read where
// apt cannot install (updated false) is no fault: images ship without a list.
func (a *aptIndex) finishRefresh(names map[string]string, err error, updated bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.loading = false
	a.cancelRefresh = nil
	if err != nil {
		if !a.closed && updated {
			a.log.Warn("toolbelt: apt package index refresh failed", "error", err)
		}
		return
	}
	a.names = names
	a.fetched = time.Now()
	a.log.Info("toolbelt: apt package index loaded", "packages", len(names))
}

// Close stops a background refresh in flight and waits for it, so no
// goroutine this index started outlives the engine that owns it.
func (a *aptIndex) Close() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.closed = true
	if a.cancelRefresh != nil {
		a.cancelRefresh()
	}
	a.mu.Unlock()
	a.refreshing.Wait()
}

// load runs apt-get update where apt can install, and parses the
// available-package list.
func (a *aptIndex) load(ctx context.Context) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, aptUpdateBudget)
	defer cancel()
	if err := a.ensureLists(ctx); err != nil && !errors.Is(err, ErrAptUnavailable) {
		// Not fatal to the parse: an index from a previous run may still
		// be on disk, and a stale one yields false negatives only.
		a.log.Warn("toolbelt: apt-get update failed, parsing whatever index is on disk", "error", err)
	}
	cmd, err := systemCommand(ctx, "apt-cache", "dumpavail")
	if err != nil {
		return nil, err
	}
	cmd.Env = aptEnv()
	pr, pw := io.Pipe()
	parsed := make(chan map[string]string, 1)
	go func() { parsed <- parseAptAvailable(pr) }()
	errSink := &lineSink{}
	err = runOwned(ctx, cmd, procIO{stdout: pw, stderr: errSink, grace: readStopGrace})
	_ = pw.CloseWithError(err) // nil reads as EOF
	names := <-parsed
	if err != nil {
		return nil, commandFailed("apt-cache dumpavail", err, errSink.tail())
	}
	if len(names) == 0 {
		return nil, errors.New("apt-cache dumpavail produced no packages")
	}
	return names, nil
}

// parseAptAvailable reads RFC822-ish package stanzas and returns
// name -> short description.
//
// It deliberately keeps only those two fields. The full stanza set is
// ~200 MB of text; names and short descriptions are 4.6 MB, which is
// everything a search result needs.
// A line longer than aptLineCap is skipped and the parse goes on; it reads r
// to its end or first error, so the writer never blocks on it.
func parseAptAvailable(r io.Reader) map[string]string {
	names := make(map[string]string, 70000)
	var pkg string
	for line := range aptLines(r) {
		switch {
		case line == "":
			pkg = ""
		case strings.HasPrefix(line, "Package: "):
			pkg = strings.TrimSpace(line[len("Package: "):])
			if _, seen := names[pkg]; !seen {
				names[pkg] = ""
			}
		case pkg != "" && strings.HasPrefix(line, "Description: "):
			if names[pkg] == "" {
				names[pkg] = strings.TrimSpace(line[len("Description: "):])
			}
		case pkg != "" && strings.HasPrefix(line, "Description-en: "):
			if names[pkg] == "" {
				names[pkg] = strings.TrimSpace(line[len("Description-en: "):])
			}
		}
	}
	return names
}

// aptLines yields r's lines without their newline, skipping each one longer
// than aptLineCap, until r's end or first error.
func aptLines(r io.Reader) iter.Seq[string] {
	return func(yield func(string) bool) {
		br := bufio.NewReaderSize(r, aptLineCap)
		for {
			raw, err := br.ReadSlice('\n')
			long := errors.Is(err, bufio.ErrBufferFull)
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = br.ReadSlice('\n')
			}
			if !long && (len(raw) > 0 || err == nil) && !yield(strings.TrimSuffix(string(raw), "\n")) {
				return
			}
			if err != nil {
				return
			}
		}
	}
}

// aptLineCap is the longest dumpavail line parseAptAvailable reads; the
// Package and Description lines it keeps are far shorter.
const aptLineCap = 64 << 10
