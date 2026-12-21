package toolbelt

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/go/jsonx/v2"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// ForgeReader is the forge reads the engine makes for its GitHub and GitLab
// sources: a release source's latest release and the assets of the release it
// installs, and an aqua package's latest release or tag. *forgeapi.Client
// satisfies it. The engine never asserts it to another type, and every lookup
// calls it, the engine keeping only the latest version it resolved, for
// Inventory; so an adapter may send each read through whichever client is
// current. Must be safe for concurrent use.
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
		proxy, err := f.askProxy(ctx)
		switch {
		case err != nil && ctx.Err() != nil:
			return nil, f.failure(ctx, err)
		case err != nil:
			return nil, err
		}
		conn.Proxy = proxy
	}
	c, err := forgeapi.Open(ctx, conn, forgeapi.WithLogger(f.log))
	if err != nil {
		return nil, f.failure(ctx, err)
	}
	f.anon = c
	return c, nil
}

// askProxy is Config.Proxy's proxy URL for f's API origin, empty to dial
// direct, or the fixed reason the anonymous client cannot use its answer.
func (f *forge) askProxy(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.proxyTarget, http.NoBody)
	if err != nil {
		return "", err
	}
	u, err := f.proxy(req)
	switch {
	case err != nil:
		return "", weburl.Fixed(f.name+" read: the outbound proxy setting failed", err)
	case u == nil:
		return "", nil
	case u.User != nil:
		return "", weburl.Fixed(f.name+" read: the outbound proxy needs a login, which the anonymous client never sends", nil)
	case u.String() == "":
		// Only nil dials direct: a URL that renders empty names no proxy.
		return "", weburl.Fixed(f.name+" read: the outbound proxy setting answered an empty URL", nil)
	}
	return u.String(), nil
}

func (f *forge) latestRelease(ctx context.Context, path string) (forgeapi.Release, error) {
	return onRepo(ctx, f, path, func(ctx context.Context, r ForgeReader, repo forgeapi.RepoRef) (forgeapi.Release, *forgeapi.Move, error) {
		rel, err := r.LatestRelease(ctx, repo)
		return rel, staleMove(err), err
	})
}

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
// another move fails the read, and so does a move met once ctx ended. Its
// failure is rendered by f.failure.
func onRepo[T any](ctx context.Context, f *forge, path string, read func(context.Context, ForgeReader, forgeapi.RepoRef) (T, *forgeapi.Move, error)) (T, error) {
	var zero T
	repo, err := forgeapi.RepoAt(f.family, path)
	if err != nil {
		return zero, f.failure(ctx, err)
	}
	r, err := f.reader(ctx)
	if err != nil {
		return zero, err
	}
	v, moved, err := read(ctx, r, repo)
	if home, ok := movedHome(moved, f.family); ok && ctx.Err() == nil {
		f.log.Warn("toolbelt: a forge repository moved; read at its new home, so update the catalog entry",
			"forge", f.family.String(), "repository", path, "moved_to", home.Selector)
		v, moved, err = read(ctx, r, home)
	}
	switch {
	case err == nil && moved == nil:
		return v, nil
	case err != nil || ctx.Err() != nil:
		return zero, f.failure(ctx, err)
	}
	return zero, weburl.Fixed(f.name+" read: "+errRepoMoved.Error(), errRepoMoved)
}

// movedHome is the new home move names on family, minted again with RepoAt so
// a selector the forge's own rules refuse is neither followed nor logged.
func movedHome(move *forgeapi.Move, family forgeapi.Family) (forgeapi.RepoRef, bool) {
	if move == nil || move.To == nil || move.To.Ref.Family != family {
		return forgeapi.RepoRef{}, false
	}
	home, err := forgeapi.RepoAt(family, move.To.Ref.Selector)
	return home, err == nil
}

// staleMove is the move a single read's refusal names: CodeRepoRefStale,
// which forgeapi answers for a repository read at its old home.
func staleMove(err error) *forgeapi.Move {
	if fe, ok := errors.AsType[*forgeapi.Error](err); ok && fe != nil && fe.Code == forgeapi.CodeRepoRefStale {
		return fe.Moved
	}
	return nil
}

// walk stops at a page that names a move, since forgeapi answers a moved
// repository's list from its new home. It reads on past a page the reader's
// own page budget stopped, up to listPageCap pages: neither forge orders these
// lists by version, so the highest may sit on a later page.
func walk[T any](ctx context.Context, list func(context.Context, ...forgeapi.ListOption) (forgeapi.Page[T], error)) ([]T, *forgeapi.Move, error) {
	var rows []T
	var after forgeapi.Cursor
	for range listPageCap {
		page, err := list(ctx, forgeapi.WithPageBound(listPageSize), forgeapi.WithAfter(after))
		capped := page.Partial != nil
		switch {
		case err != nil:
			return nil, nil, err
		case page.Moved != nil:
			return nil, page.Moved, nil
		case capped && page.Partial.Reason != forgeapi.PartialPaginationCap:
			return nil, nil, partialList(page.Partial.Reason)
		case page.Next == "" && !capped:
			return append(rows, page.Items...), nil, nil
		case page.Next == "" || page.Next == after:
			return nil, nil, stalledList(capped && len(page.Items) == 0)
		}
		rows = append(rows, page.Items...)
		after = page.Next
	}
	return nil, nil, errListPastCap
}

// incompleteListError is a version list walk that cannot see every row, with
// why: an unread row may hold the highest version.
type incompleteListError string

func (e incompleteListError) Error() string { return string(e) }

// errListPastCap is a list still going after listPageCap pages.
const errListPastCap incompleteListError = "the version list runs past the page cap"

func partialList(reason forgeapi.PartialReason) incompleteListError {
	if reason == forgeapi.PartialSSOWithheld {
		return "GitHub withheld the rows of an organization whose single sign-on the credential is not authorized for: authorize the credential for it"
	}
	return incompleteListError("the forge answered only part of the version list (" + reason.String() + ")")
}

// stalledList's unpaged is a capped page with no rows, forgeapi's answer for a
// reader whose page budget admits no page.
func stalledList(unpaged bool) incompleteListError {
	if unpaged {
		return "the reader's list page budget lets no further page of the version list be read: allow it at least one list page"
	}
	return "the forge named no new page to continue the version list from"
}

// failure is err, a failed read of f under ctx, as the engine returns it. A
// read whose ctx ended failed because it ended, whatever err is, with only
// ctx's error under it. Otherwise the text names the forge, then the error
// that decides the class, so a rate limit's message and ForgeRateLimit come
// from one limit read now. A forge answer forgeapi could not read or that
// named another resource is ErrUpstream, but not a credential source's
// refusal: the source, not the forge, refused that attempt.
func (f *forge) failure(ctx context.Context, err error) error {
	op := f.name + " read"
	if end := ctx.Err(); end != nil {
		return endedRead(op, end)
	}
	if holdsNilForgeError(err) {
		return weburl.Fixed(op+" failed: the reader's error holds a nil *forgeapi.Error", nil)
	}
	switch held, limit := firstLimit(err); {
	case held != nil:
		return &rateLimitedError{err: weburl.Fixed(op+": "+held.Error(), err), limit: held.limit}
	case limit != nil:
		return &rateLimitedError{err: weburl.Fixed(op+": "+limit.Error(), err), limit: forgeRateLimit(limit, time.Now())}
	}
	fe, ok := errors.AsType[*forgeapi.Error](err)
	if !ok {
		return plainFailure(op, err)
	}
	msg := op + ": " + fe.Error()
	unread := fe.Code == forgeapi.CodeValidation && fe.Status >= 200 && fe.Status < 300
	switch {
	case fe.Retryable, !fe.Source && (unread || fe.Code == forgeapi.CodeAnswerMismatch):
		return weburl.Fixed(msg, upstreamError{ErrUpstream, err})
	case fe.Status >= http.StatusInternalServerError:
		return weburl.Fixed(msg, upstreamError{ErrUpstreamRefused, err})
	}
	return weburl.Fixed(msg, err)
}

// holdsNilForgeError reports whether err's tree holds a nil *forgeapi.Error,
// whose methods dereference it.
func holdsNilForgeError(err error) bool {
	if fe, ok := asForgeError(err); ok && fe == nil {
		return true
	}
	return slices.ContainsFunc(causes(err), holdsNilForgeError)
}

func endedRead(op string, end error) error {
	if errors.Is(end, context.DeadlineExceeded) {
		return weburl.Fixed(op+" timed out", upstreamError{ErrUpstream, end})
	}
	return weburl.Fixed(op+" canceled", end)
}

func plainFailure(op string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return weburl.Fixed(op+" timed out", upstreamError{ErrUpstream, err})
	}
	if il, ok := errors.AsType[incompleteListError](err); ok {
		return weburl.Fixed(op+": "+string(il), err)
	}
	return weburl.Fixed(op+" failed", err)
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
	held, fe := firstLimit(err)
	switch {
	case held != nil:
		return held.limit, true
	case fe != nil:
		return forgeRateLimit(fe, time.Now()), true
	}
	return ForgeRateLimit{}, false
}

// firstLimit walks err's tree in the order errors.As does, an As method
// included, to its first rate limit: an engine error holding one as read when
// its read failed, or a rate-limit *forgeapi.Error. Both are nil when the tree
// holds none.
func firstLimit(err error) (*rateLimitedError, *forgeapi.Error) {
	if held, ok := err.(*rateLimitedError); ok {
		return held, nil
	}
	if fe, ok := asForgeError(err); ok && fe != nil && (fe.Kind == forgeapi.KindRateLimited || fe.Code == forgeapi.CodeReserveHeld) {
		return nil, fe
	}
	for _, e := range causes(err) {
		if held, fe := firstLimit(e); held != nil || fe != nil {
			return held, fe
		}
	}
	return nil, nil
}

// asForgeError is err itself as a *forgeapi.Error, read as errors.As reads
// one error of a tree, an As method included.
func asForgeError(err error) (*forgeapi.Error, bool) {
	fe, ok := err.(*forgeapi.Error)
	if as, can := err.(interface{ As(any) bool }); !ok && can {
		ok = as.As(&fe)
	}
	return fe, ok
}

// causes is what err wraps, as errors.As unwraps it: nothing for a nil
// *forgeapi.Error, whose Unwrap dereferences it.
func causes(err error) []error {
	if fe, ok := err.(*forgeapi.Error); ok && fe == nil {
		return nil
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return []error{u.Unwrap()}
	case interface{ Unwrap() []error }:
		return u.Unwrap()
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

// onTheWire is t where UnixMillis holds it, its milliseconds 1 to
// jsonx.MaxSafeInteger, else the zero time. The bounds are compared before
// UnixMilli, which is undefined past int64.
func onTheWire(t time.Time) time.Time {
	if t.Before(time.UnixMilli(1)) || !t.Before(time.UnixMilli(jsonx.MaxSafeInteger+1)) {
		return time.Time{}
	}
	return t
}
