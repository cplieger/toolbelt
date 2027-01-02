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

// aptIndex is the searchable Debian package list and the name oracle the
// install gate consults (installer.aptKnownName). It is parsed once from
// apt's own index (apt-cache dumpavail, 68,799 packages on trixie) and
// searched in memory, since a per-keystroke apt-cache search measured
// about 0.5s. The refresh is lazy, so a consumer that never searches never
// fetches it. No Section filter: one dropped python3 and libc6-dev, so
// ranking plus a result cap keeps the list usable (rankAptNames).
type aptIndex struct {
	log *slog.Logger
	// life is how long a fetch of the lists may run: the engine's, nil for no end.
	life  context.Context
	names map[string]string // package name -> short description
	// lists is the last fetch of the package lists, nil before the first.
	lists   *listsFetch
	fetched time.Time

	// No log call runs under mu: a handler may call into the engine, whose
	// Shutdown takes mu while it holds the engine's admission lock.
	mu         sync.RWMutex
	refreshing sync.WaitGroup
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

// aptUpdateAgain is how long a failed update counts: the next caller after that starts
// another one. It doubles with each failure in a row, up to 15 times as much, since a
// source of the host can be broken for good. A search asks with each key that is pressed.
// A var for tests.
var aptUpdateAgain = time.Minute

// aptListsDir is where apt stores the package indexes it downloads. A var for tests.
var aptListsDir = "/var/lib/apt/lists"

// listsFetch is one `apt-get update`, or the look that none is needed. The fields below
// done are set once it is closed.
type listsFetch struct {
	first  bool // none before it in this process
	done   chan struct{}
	err    error
	ended  time.Time
	failed int  // failures in a row up to this one, 0 for a good one
	ran    bool // apt-get ran
}

// over reports a fetch that failed long enough ago for another one.
func (f *listsFetch) over() bool {
	select {
	case <-f.done:
		return f.err != nil && time.Since(f.ended) >= aptUpdateAgain*time.Duration(min(1<<min(f.failed-1, 4), 15))
	default:
		return false
	}
}

// ensureLists waits, for as long as ctx lets it, until an `apt-get update` of this process
// has come to its end, and starts one when none runs or worked. Required, not an
// optimisation: both consumer images delete /var/lib/apt/lists at build time, and
// `apt-get install` does not refresh it itself, so the first install in a fresh container
// would fail "Unable to locate package" for one that plainly exists.
// Does not re-run on a merely stale index: that fails as a clear
// install error instead of costing a network round trip per converge.
//
// The update belongs to nobody who waits for it: one of them who gives up must not end it
// for the others, and its failure must not last until the app is started again. Where a
// failed one has left a part of the lists, that part is used, and nobody waits for the
// next try.
func (a *aptIndex) ensureLists(ctx context.Context) error {
	if a == nil {
		return nil
	}
	if err := aptUnavailable(); err != nil {
		return err
	}
	f, first := a.fetchLists()
	if !first && aptListsOnDisk() {
		return nil
	}
	select {
	case <-f.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if f.err != nil && aptListsOnDisk() {
		return nil
	}
	return f.err
}

// fetchLists is the fetch to wait for: the one that runs or worked, else a new one. first
// reports that none came to its end before it.
func (a *aptIndex) fetchLists() (f *listsFetch, first bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lists != nil && !a.lists.over() {
		return a.lists, a.lists.first
	}
	f = &listsFetch{done: make(chan struct{}), first: a.lists == nil}
	if !f.first {
		f.failed = a.lists.failed
	}
	a.lists = f
	if a.closed {
		f.err, f.failed = ErrShuttingDown, f.failed+1
		close(f.done)
		return f, f.first
	}
	life := a.life
	if life == nil {
		life = context.Background()
	}
	a.refreshing.Go(func() {
		f.ran = !f.first || !aptListsOnDisk()
		if f.ran {
			f.err = updateLists(life)
		}
		f.ended, f.failed = time.Now(), f.failed+1
		if f.err == nil {
			f.failed = 0
		}
		close(f.done)
		// After done: a handler of the log may ask for the list itself.
		if f.err != nil && life.Err() == nil {
			a.log.Warn("tools.apt_index.update_failed", "detail", "apt-get update failed, so the list of packages on the disk is read as it is, and a later search or install tries again.", "reason", loggedReason(f.err))
		}
	})
	return f, f.first
}

func updateLists(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, aptUpdateBudget)
	defer cancel()
	// Without the option it ends with 0 when it reached a part of the sources or none
	// (tried with apt 2.4.15, 2.6.2, 2.8.4 and 3.0.4).
	cmd, err := systemCommand(ctx, "apt-get", "-qq", "-o", "APT::Update::Error-Mode=any", "update")
	if err != nil {
		return err
	}
	cmd.Env = aptEnv()
	return runTail(ctx, cmd, "apt-get update")
}

// aptListsOnDisk reports whether aptListsDir holds a package index, of all sources or of
// some. An update that fetched nothing leaves the lock file and two folders there.
func aptListsOnDisk() bool {
	entries, err := os.ReadDir(aptListsDir)
	return err == nil && slices.ContainsFunc(entries, func(e os.DirEntry) bool { return strings.Contains(e.Name(), "_Packages") })
}

func newAptIndex(log *slog.Logger) *aptIndex {
	return &aptIndex{log: log}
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

// stale reports whether the index needs a refresh: never loaded, older than the TTL, read
// before the last update, or missing what a failed update is due to fetch again.
func (a *aptIndex) stale() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return len(a.names) == 0 || time.Since(a.fetched) > aptIndexTTL || a.behind() ||
		a.lists != nil && a.lists.over()
}

// behind reports names that were read before the last update, which adds to the lists even
// when one source fails. The caller holds mu.
func (a *aptIndex) behind() bool {
	if a.lists == nil {
		return false
	}
	select {
	case <-a.lists.done:
		return a.lists.ran && a.lists.ended.After(a.fetched)
	default:
		return false
	}
}

// Search ranks the package list against a query. It returns (nil, 0,
// false) when no index is available, which a consumer must render as "apt
// search is unavailable", not as an empty result. A query without a word of
// aptMinQuery bytes returns nothing: one character matches tens of thousands
// of names.
func (a *aptIndex) Search(query string) (hits []AptHit, matched int, ok bool) {
	typed := func(word string) bool { return len(word) >= aptMinQuery }
	if a == nil || !slices.ContainsFunc(newSearchText(query).words, typed) {
		return nil, 0, a != nil && a.ready()
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if len(a.names) == 0 {
		return nil, 0, false
	}
	hits, matched = rankAptNames(a.names, query)
	return hits, matched, true
}

// aptMinQuery is the shortest word the package corpus answers.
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
	text := newSearchText(q)
	var ranked []scored
	for name, desc := range names {
		_, score := text.match(name, nil, desc)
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

// ensure makes the index usable as an oracle, synchronously: the lists on
// disk and the names parsed into memory. The install path calls it rather
// than the lazy refresh because, without a parsed index,
// installer.aptKnownName refuses any name holding an apt expansion
// character, so `docker.io` or `g++` would fail until a search ran first.
func (a *aptIndex) ensure(ctx context.Context) error {
	if a == nil {
		return nil
	}
	if err := a.ensureLists(ctx); err != nil {
		return err
	}
	a.mu.RLock()
	current := len(a.names) > 0 && !a.behind()
	a.mu.RUnlock()
	if current {
		return nil
	}
	began := time.Now()
	names, err := loadAptNames(ctx)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.names, a.fetched = names, began
	a.mu.Unlock()
	a.log.Info("tools.apt_index.loaded", "detail", "The list of Debian packages is loaded.", "packages", len(names))
	return nil
}

// knownName reports whether pkg is a literal package name apt knows,
// ensuring the index first. It must run before anything else asks apt
// about the name: apt retries an unmatched token as an unanchored regex
// (apt 3.0.3, measured: `apt-get install -s -- 'jq.'` plans 1366 packages)
// and `apt-cache policy` expands the same way. With no index the fallback
// refuses any name holding an expansion character: false negatives only.
func (a *aptIndex) knownName(ctx context.Context, pkg string) error {
	if !aptValidName(pkg) {
		return errors.New("invalid package name")
	}
	if a != nil {
		if err := a.ensure(ctx); err != nil {
			a.log.Warn("tools.apt_index.unavailable", "detail", "The list of Debian packages could not be renewed, so a package's name is checked against the one from before or, without one, by its form alone.", "reason", loggedReason(err))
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

// refresh updates the package index on its own goroutine under ctx, at most
// one refresh at a time, and never after stop. Where apt cannot install it
// reads the list on disk once, so a search can still say what apt would
// offer, and never runs apt-get update.
//
// refresh returns without waiting; a caller that needs the result waits on
// a.refreshing.
func (a *aptIndex) refresh(ctx context.Context) {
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
	a.loading = true
	a.refreshing.Go(func() {
		_ = a.ensureLists(ctx) // which says in the log what went wrong
		began := time.Now()
		names, err := loadAptNames(ctx)
		a.finishRefresh(names, err, update, began)
	})
}

// finishRefresh records a background refresh's outcome. A failed refresh
// keeps whatever list is already parsed: stale rather than none, the same
// keep-last-good posture the catalog refresh takes. A failed disk read where
// apt cannot install (updated false) is no fault: images ship without a list.
func (a *aptIndex) finishRefresh(names map[string]string, err error, updated bool, began time.Time) {
	a.mu.Lock()
	a.loading = false
	if err == nil {
		a.names, a.fetched = names, began
	}
	closed := a.closed
	a.mu.Unlock()
	switch {
	case err == nil:
		a.log.Info("tools.apt_index.loaded", "detail", "The list of Debian packages is loaded.", "packages", len(names))
	case !closed && updated:
		a.log.Warn("tools.apt_index.refresh_failed", "detail", "The list of Debian packages could not be loaded, so a search uses the one from before, if there is one.", "reason", loggedReason(err))
	}
}

// stop refuses later refreshes; the one in flight ends with its ctx.
func (a *aptIndex) stop() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
}

// wait returns once the refresh in flight, if any, has finished. Call it
// after stop, so no goroutine this index started outlives its engine.
func (a *aptIndex) wait() {
	if a != nil {
		a.refreshing.Wait()
	}
}

// loadAptNames parses the available-package list. Ask ensureLists first.
func loadAptNames(ctx context.Context) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, aptUpdateBudget)
	defer cancel()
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
