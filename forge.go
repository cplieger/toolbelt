package toolbelt

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/go/jsonx/v2"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// ForgeReader is the forge reads the engine makes for its GitHub and GitLab
// sources: a release source's latest release and the assets of the release it
// installs, and an aqua package's latest release or tag. *forgeapi.Client
// satisfies it. The engine neither asserts it to another type nor keeps an
// answer, so an adapter may send each read through whichever client is current.
// Must be safe for concurrent use.
type ForgeReader interface {
	LatestRelease(ctx context.Context, repo forgeapi.RepoRef) (forgeapi.Release, error)
	ListReleases(ctx context.Context, repo forgeapi.RepoRef, opts ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Release], error)
	ListTags(ctx context.Context, repo forgeapi.RepoRef, opts ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Tag], error)
	ReleaseByTag(ctx context.Context, repo forgeapi.RepoRef, tag string) (forgeapi.Release, error)
}

var _ ForgeReader = (*forgeapi.Client)(nil)

// minRateLimitWait is ForgeRateLimit.ResetAt's wait after a limit that names
// no time and leaves the budget unspent: GitHub's advised wait
// (https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api#exceeding-the-rate-limit).
const minRateLimitWait = time.Minute

// forges are the forges a source can name.
type forges struct{ github, gitlab *forge }

// of is the forge a release source's host names.
func (f forges) of(host string) *forge {
	if host == releaseHostGitLab {
		return f.gitlab
	}
	return f.github
}

// forge is github.com or gitlab.com as the engine reads it: through the app's
// reader, or else through the engine's own anonymous forgeapi client, opened
// on the first read and kept once it opens.
type forge struct {
	passed ForgeReader
	proxy  func(*http.Request) (*url.URL, error)
	log    *slog.Logger
	anon   *forgeapi.Client
	// name is the forge in error text.
	name string
	// proxyTarget is the API origin Config.Proxy is asked about.
	proxyTarget string
	conn        forgeapi.Connection
	family      forgeapi.Family
	mu          sync.Mutex
}

// newForge is the engine's reader of family's public instance: passed, or
// an anonymous client on the instance's constant bases.
func newForge(family forgeapi.Family, passed ForgeReader, proxy func(*http.Request) (*url.URL, error), log *slog.Logger) *forge {
	f := &forge{family: family, passed: passed, proxy: proxy, log: log}
	if family == forgeapi.FamilyGitLab {
		f.name, f.proxyTarget = "GitLab", "https://gitlab.com:443/"
		f.conn = forgeapi.Connection{WebBaseURL: "https://gitlab.com", Anonymous: true}
	} else {
		f.name, f.proxyTarget = "GitHub", "https://api.github.com:443/"
		f.conn = forgeapi.Connection{WebBaseURL: "https://github.com", APIBaseURL: "https://api.github.com", Anonymous: true}
	}
	return f
}

// reader is the app's reader, or the engine's anonymous client, opened now
// when no read has opened it. A failed open fails only this read.
func (f *forge) reader(ctx context.Context) (ForgeReader, error) {
	if f.passed != nil {
		return f.passed, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.anon != nil {
		return f.anon, nil
	}
	conn := f.conn
	if f.proxy != nil {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.proxyTarget, http.NoBody)
		if err != nil {
			return nil, err
		}
		u, err := f.proxy(req)
		if err != nil {
			return nil, weburl.Fixed(f.name+" read: the outbound proxy setting failed", err)
		}
		if u != nil {
			conn.Proxy = u.String()
		}
	}
	c, err := forgeapi.Open(ctx, conn, forgeapi.WithLogger(f.log))
	if err != nil {
		return nil, weburl.Fixed(f.name+" read: the outbound proxy cannot serve the anonymous client: it needs a login, or its URL is one forgeapi refuses", err)
	}
	f.anon = c
	return c, nil
}

// latestRelease is the release the forge names the latest of the repository
// at path.
func (f *forge) latestRelease(ctx context.Context, path string) (forgeapi.Release, error) {
	return onRepo(ctx, f, path, func(ctx context.Context, r ForgeReader, repo forgeapi.RepoRef) (forgeapi.Release, *forgeapi.Move, error) {
		rel, err := r.LatestRelease(ctx, repo)
		return rel, staleMove(err), err
	})
}

// releaseByTag is the release of tag in the repository at path.
func (f *forge) releaseByTag(ctx context.Context, path, tag string) (forgeapi.Release, error) {
	return onRepo(ctx, f, path, func(ctx context.Context, r ForgeReader, repo forgeapi.RepoRef) (forgeapi.Release, *forgeapi.Move, error) {
		rel, err := r.ReleaseByTag(ctx, repo, tag)
		return rel, staleMove(err), err
	})
}

// releases is every release of the repository at path, newest first.
func (f *forge) releases(ctx context.Context, path string) ([]forgeapi.Release, error) {
	return onRepo(ctx, f, path, func(ctx context.Context, r ForgeReader, repo forgeapi.RepoRef) ([]forgeapi.Release, *forgeapi.Move, error) {
		return walk(ctx, func(ctx context.Context, opts ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Release], error) {
			return r.ListReleases(ctx, repo, opts...)
		})
	})
}

// tags is every tag of the repository at path, in no documented order.
func (f *forge) tags(ctx context.Context, path string) ([]forgeapi.Tag, error) {
	return onRepo(ctx, f, path, func(ctx context.Context, r ForgeReader, repo forgeapi.RepoRef) ([]forgeapi.Tag, *forgeapi.Move, error) {
		return walk(ctx, func(ctx context.Context, opts ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Tag], error) {
			return r.ListTags(ctx, repo, opts...)
		})
	})
}

// errRepoMoved is a repository that moved again at the new home the read
// followed it to, or whose new home the forge did not name.
var errRepoMoved = errors.New("the repository moved and the read cannot follow it: a move is followed once, to the home the forge names")

// onRepo runs read on the repository at path through f's reader. A repository
// that moved is read once more at the new home the forge names on the same
// forge, with a warning naming both, so its catalog entry can be updated;
// another move fails the read. Its failure is rendered by f.failure.
func onRepo[T any](ctx context.Context, f *forge, path string, read func(context.Context, ForgeReader, forgeapi.RepoRef) (T, *forgeapi.Move, error)) (T, error) {
	var zero T
	repo, err := forgeapi.RepoAt(f.family, path)
	if err != nil {
		return zero, f.failure(err)
	}
	r, err := f.reader(ctx)
	if err != nil {
		return zero, err
	}
	v, moved, err := read(ctx, r, repo)
	if moved != nil && moved.To != nil && moved.To.Ref.Family == f.family {
		f.log.Warn("toolbelt: a forge repository moved; read at its new home, so update the catalog entry",
			"forge", f.family.String(), "repository", path, "moved_to", moved.To.Ref.Selector)
		v, moved, err = read(ctx, r, moved.To.Ref)
	}
	switch {
	case err != nil:
		return zero, f.failure(err)
	case moved != nil:
		return zero, weburl.Fixed(f.name+" read: "+errRepoMoved.Error(), errRepoMoved)
	}
	return v, nil
}

// staleMove is the move a single read's refusal names: CodeRepoRefStale,
// which forgeapi answers for a repository read at its old home.
func staleMove(err error) *forgeapi.Move {
	if fe, ok := errors.AsType[*forgeapi.Error](err); ok && fe.Code == forgeapi.CodeRepoRefStale {
		return fe.Moved
	}
	return nil
}

// walk reads list's pages from the first, listPageSize rows each, until a page
// names no next one, and stops at a page that names a move: forgeapi answers a
// moved repository's list from its new home. A walk still going after
// listPageCap pages is errIncompleteWalk, since neither forge orders these
// lists by version, and so is a page that left rows out.
func walk[T any](ctx context.Context, list func(context.Context, ...forgeapi.ListOption) (forgeapi.Page[T], error)) ([]T, *forgeapi.Move, error) {
	var rows []T
	var after forgeapi.Cursor
	for range listPageCap {
		page, err := list(ctx, forgeapi.WithPageBound(listPageSize), forgeapi.WithAfter(after))
		switch {
		case err != nil:
			return nil, nil, err
		case page.Moved != nil:
			return nil, page.Moved, nil
		case page.Partial != nil:
			return nil, nil, errIncompleteWalk
		}
		rows = append(rows, page.Items...)
		if page.Next == "" {
			return rows, nil, nil
		}
		after = page.Next
	}
	return nil, nil, errIncompleteWalk
}

// failure is err, a failed read of f, as the engine returns it. Its text names
// the forge and, for a forgeapi failure, forgeapi's operation, code, status
// and message, which name no credential; never the text of an app's own
// error. A rate limit is read once, now, for ForgeRateLimitOf. Otherwise a
// failure forgeapi marks retryable matches ErrUpstream, and a 5xx it does not,
// ErrUpstreamRefused.
func (f *forge) failure(err error) error {
	op := f.name + " read"
	if errors.Is(err, context.Canceled) {
		return weburl.Fixed(op+" canceled", err)
	}
	fe, ok := errors.AsType[*forgeapi.Error](err)
	if !ok {
		if errors.Is(err, context.DeadlineExceeded) {
			return weburl.Fixed(op+" timed out", upstreamError{ErrUpstream, err})
		}
		if errors.Is(err, errIncompleteWalk) {
			return weburl.Fixed(op+": "+errIncompleteWalk.Error(), err)
		}
		return weburl.Fixed(op+" failed", err)
	}
	msg := op + ": " + fe.Error()
	if limit := limitOnTree(err); limit != nil {
		return &rateLimitedError{err: weburl.Fixed(msg, err), limit: forgeRateLimit(limit, time.Now())}
	}
	switch {
	case fe.Retryable:
		return weburl.Fixed(msg, upstreamError{ErrUpstream, err})
	case fe.Status >= http.StatusInternalServerError:
		return weburl.Fixed(msg, upstreamError{ErrUpstreamRefused, err})
	}
	return weburl.Fixed(msg, err)
}

// rateLimitedError is a forge read refused or held under a rate limit, with the
// limit as the engine read it when the read failed: forgeapi's RetryAfter
// counts from then, so every view of the failed job carries one reset_at.
type rateLimitedError struct {
	err   error
	limit ForgeRateLimit
}

func (e *rateLimitedError) Error() string { return e.err.Error() }
func (e *rateLimitedError) Unwrap() error { return e.err }

// ForgeRateLimitOf reads the forge rate limit behind err, reporting false when
// err holds none. The limit is the first *forgeapi.Error on err's tree, in the
// order errors.As walks it, that is a rate limit: Kind KindRateLimited, the
// forge refused under a limit, or Code CodeReserveHeld, forgeapi held the read
// unsent because a limit or the mutation reserve holds its pool. Every field
// comes from that one error, and ResetAt counts its RetryAfter from now. On an
// error the engine returned, it is the limit as the engine read it when the
// read failed, which Job.RateLimit and the HTTP API's rate_limit carry.
func ForgeRateLimitOf(err error) (ForgeRateLimit, bool) {
	if rl, ok := errors.AsType[*rateLimitedError](err); ok {
		return rl.limit, true
	}
	if fe := limitOnTree(err); fe != nil {
		return forgeRateLimit(fe, time.Now()), true
	}
	return ForgeRateLimit{}, false
}

// limitOnTree is ForgeRateLimitOf's error: the first rate-limit
// *forgeapi.Error on err's tree, nil when there is none.
func limitOnTree(err error) *forgeapi.Error {
	if fe, ok := err.(*forgeapi.Error); ok && fe != nil && (fe.Kind == forgeapi.KindRateLimited || fe.Code == forgeapi.CodeReserveHeld) {
		return fe
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return limitOnTree(u.Unwrap())
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			if fe := limitOnTree(e); fe != nil {
				return fe
			}
		}
	}
	return nil
}

// forgeRateLimit is fe's wire form, read at now.
func forgeRateLimit(fe *forgeapi.Error, now time.Time) ForgeRateLimit {
	return ForgeRateLimit{
		Family:        fe.Family.String(),
		ResetAt:       unixMilli(forgeReset(fe, now)),
		Authenticated: !fe.Anonymous,
		Secondary:     fe.Secondary,
	}
}

// forgeReset is when fe's forge allows the next read: a hold's end where
// forgeapi held the read and names one; else the budget's reset where the
// budget is spent, and now plus RetryAfter where that is later or the budget
// is not spent; else a minute from now, except zero for a spent budget that
// names no time. A time UnixMillis cannot hold counts as none.
func forgeReset(fe *forgeapi.Error, now time.Time) time.Time {
	reset := onTheWire(fe.Reset)
	if fe.Code == forgeapi.CodeReserveHeld && !reset.IsZero() {
		return reset
	}
	spent := fe.Remaining == 0
	if !spent {
		reset = time.Time{}
	}
	if fe.RetryAfter > 0 {
		if at := onTheWire(now.Add(fe.RetryAfter)); at.After(reset) {
			reset = at
		}
	}
	if reset.IsZero() && !spent {
		reset = now.Add(minRateLimitWait)
	}
	return reset
}

// onTheWire is t where UnixMillis holds it, else the zero time.
func onTheWire(t time.Time) time.Time {
	if ms := t.UnixMilli(); ms <= 0 || ms > jsonx.MaxSafeInteger {
		return time.Time{}
	}
	return t
}
