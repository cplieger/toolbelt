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
	"github.com/cplieger/go/core/jsonx"
	"github.com/cplieger/toolbelt/v3/internal/verdict"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// ForgeReader is the forge reads the engine makes for its GitHub and GitLab
// sources: a release source's latest release and the assets of the release it
// installs, an aqua package's latest release or tag, the release of a file whose
// definition states no checksum, and the newest releases of a tool with
// Tool.Prereleases. *forgeapi.Client satisfies it. Every lookup
// calls it, the engine keeping only the latest version it resolved, for
// Inventory; so an adapter may send each read through whichever client is
// current. An error a read returns is read once, when it fails, and stays
// under the engine's error. Must be safe for concurrent use.
//
// GitHub's word on who built a file needs a *forgeapi.Client. An adapter gives
// the current one through a method ForgeClient() *forgeapi.Client. Without it, or
// with nil, the engine asks with an anonymous client of its own.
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
// when no read has opened it. A failed open fails only this read. It asks
// Config.Proxy and opens holding no lock, so two first reads may both open:
// the first client kept is the one both get, and the other is closed.
func (f *forge) reader(ctx context.Context) (ForgeReader, error) {
	if f.passed != nil {
		return f.passed, nil
	}
	return f.anonymous(ctx)
}

// anonymous is the engine's own client.
func (f *forge) anonymous(ctx context.Context) (*forgeapi.Client, error) {
	f.mu.Lock()
	kept := f.anon
	f.mu.Unlock()
	if kept != nil {
		return kept, nil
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
	f.mu.Lock()
	if f.anon == nil {
		f.anon = c
	}
	kept = f.anon
	f.mu.Unlock()
	if kept != c {
		c.Close()
	}
	return kept, nil
}

func (f *forge) askProxy(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.proxyTarget, http.NoBody)
	if err != nil {
		return "", err
	}
	u, err := f.proxy(req)
	switch {
	case err != nil:
		return "", &forgeReadError{msg: f.name + " read: the outbound proxy setting failed", cause: err}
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
	rel, _, err := onRepo(ctx, f, path, func(ctx context.Context, r ForgeReader, repo forgeapi.RepoRef) (forgeapi.Release, *forgeapi.Move, error) {
		rel, err := r.LatestRelease(ctx, repo)
		return rel, nil, err
	})
	return rel, err
}

// releaseByTag is the release tagged tag of the repository at path, with the
// path of the home it was read at.
func (f *forge) releaseByTag(ctx context.Context, path, tag string) (forgeapi.Release, string, error) {
	return onRepo(ctx, f, path, func(ctx context.Context, r ForgeReader, repo forgeapi.RepoRef) (forgeapi.Release, *forgeapi.Move, error) {
		rel, err := r.ReleaseByTag(ctx, repo, tag)
		return rel, nil, err
	})
}

// releases is every release of the repository at path, newest first.
func (f *forge) releases(ctx context.Context, path string) ([]forgeapi.Release, error) {
	rels, _, err := onRepo(ctx, f, path, func(ctx context.Context, r ForgeReader, repo forgeapi.RepoRef) ([]forgeapi.Release, *forgeapi.Move, error) {
		return walk(ctx, func(ctx context.Context, opts ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Release], error) {
			return r.ListReleases(ctx, repo, opts...)
		})
	})
	return rels, err
}

// newestReleases gives visit the releases of the repository at path, newest
// first, a small page at a time until visit has enough: a page of 100 can pass
// forgeapi's limit for one answer where a release has hundreds of files. It
// ends after pages; drafts the reader may see are included.
func (f *forge) newestReleases(ctx context.Context, path string, pages int, visit func([]forgeapi.Release) (enough bool)) error {
	visited := false
	_, _, err := onRepo(ctx, f, path, func(ctx context.Context, r ForgeReader, repo forgeapi.RepoRef) (struct{}, *forgeapi.Move, error) {
		if visited {
			return struct{}{}, nil, errHalfRead
		}
		var after forgeapi.Cursor
		for range pages {
			page, err := r.ListReleases(ctx, repo, forgeapi.WithPageBound(newestReleasePageSize), forgeapi.WithAfter(after))
			switch {
			case err != nil:
				return struct{}{}, nil, err
			case page.Moved != nil:
				return struct{}{}, page.Moved, nil
			case page.Partial != nil && page.Partial.Reason != forgeapi.PartialPaginationCap:
				return struct{}{}, nil, partialList(page.Partial.Reason)
			}
			visited = true
			if visit(page.Items) || page.Next == "" || page.Next == after {
				break
			}
			after = page.Next
		}
		return struct{}{}, nil, nil
	})
	return err
}

// Each page costs one of the 60 requests an hour that GitHub gives an anonymous
// client, so a search for a prerelease ends after 30 releases. One for a version
// that is old enough goes on to 100, since a repository can publish several a day.
const (
	newestReleasePageSize = 10
	prereleasePages       = 3
	olderReleasePages     = 10
)

// tags is every tag of the repository at path, in no documented order.
func (f *forge) tags(ctx context.Context, path string) ([]forgeapi.Tag, error) {
	tags, _, err := onRepo(ctx, f, path, func(ctx context.Context, r ForgeReader, repo forgeapi.RepoRef) ([]forgeapi.Tag, *forgeapi.Move, error) {
		return walk(ctx, func(ctx context.Context, opts ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Tag], error) {
			return r.ListTags(ctx, repo, opts...)
		})
	})
	return tags, err
}

// errRepoMoved is a repository that moved again at the new home the read
// followed it to, or whose new home the forge did not name.
var errRepoMoved = errors.New("the repository moved and the read cannot follow it: a move is followed once, to the home the forge names")

// onRepo runs read on the repository at path through f's reader. It returns
// what the read that answered read, with that read's selector as home: path,
// or the new home a move named.
//
// A refused sign-in gets one more read without one. An organization can refuse
// a key for its single sign-on or the address it comes from, and still show its
// public repositories to everybody.
func onRepo[T any](ctx context.Context, f *forge, path string, read func(context.Context, ForgeReader, forgeapi.RepoRef) (T, *forgeapi.Move, error)) (v T, home string, err error) {
	r, err := f.reader(ctx)
	if err != nil {
		return v, "", err
	}
	v, home, err = readRepo(ctx, f, r, path, read)
	failed, ok := verdict.AsType[*forgeReadError](err)
	if !ok || !failed.signInRefused {
		return v, home, err
	}
	var public T
	anon, aerr := f.anonymous(ctx)
	if aerr == nil {
		public, home, aerr = readRepo(ctx, f, anon, path, read)
	}
	if aerr == nil || ctx.Err() != nil {
		return public, home, aerr
	}
	// A caller goes on from a missing release to the tags, which can be public.
	if hidden, ok := verdict.AsType[*forgeReadError](aerr); ok {
		failed.missing = hidden.missing
	}
	return v, "", err
}

// readRepo is onRepo's read through r.
func readRepo[T any](ctx context.Context, f *forge, r ForgeReader, path string, read func(context.Context, ForgeReader, forgeapi.RepoRef) (T, *forgeapi.Move, error)) (v T, home string, err error) {
	var zero T
	repo, err := forgeapi.RepoAt(f.family, path)
	if err != nil {
		return zero, "", f.failure(ctx, err)
	}
	for followed := false; ; followed = true {
		var moved *forgeapi.Move
		if v, moved, err = read(ctx, r, repo); err == nil && moved == nil {
			return v, repo.Selector, nil
		}
		if repo, err = f.next(ctx, path, err, moved, followed); err != nil {
			return zero, "", err
		}
	}
}

// next decides a failed attempt in one order: ctx, then the error's validity,
// then the move a page or a repo_ref_stale first forge error names, followed
// once to the new home on the same forge, then the error's class. It returns
// that home to read, or the read's failure.
func (f *forge) next(ctx context.Context, path string, err error, moved *forgeapi.Move, followed bool) (forgeapi.RepoRef, error) {
	op := f.name + " read"
	if end := ctx.Err(); end != nil {
		return forgeapi.RepoRef{}, endedRead(op, end)
	}
	fault, moved, refused := f.judge(err, moved)
	if refused != nil {
		return forgeapi.RepoRef{}, refused
	}
	home, ok := movedHome(moved, f.family)
	switch {
	case ok && !followed:
		return home, f.follow(ctx, path, home)
	case err != nil:
		return forgeapi.RepoRef{}, f.render(err, fault)
	}
	return forgeapi.RepoRef{}, weburl.Fixed(op+": "+errRepoMoved.Error(), errRepoMoved)
}

// follow logs the move to home, so the catalog entry can be updated, and
// refuses it when ctx ended meanwhile: the warning runs the app's log handler.
func (f *forge) follow(ctx context.Context, path string, home forgeapi.RepoRef) error {
	f.log.Warn("tools.repository.moved", "detail", "The repository of a tool has moved and is looked up at its new place, so the entry that names the old one is out of date.",
		"forge", f.family.String(), "repository", path, "moved_to", home.Selector)
	if end := ctx.Err(); end != nil {
		return endedRead(f.name+" read", end)
	}
	return nil
}

// judge is next's reading of a live attempt's error.
func (f *forge) judge(err error, moved *forgeapi.Move) (readFault, *forgeapi.Move, error) {
	op := f.name + " read"
	if il, ok := err.(incompleteListError); ok {
		return readFault{}, nil, weburl.Fixed(op+": "+string(il), il)
	}
	if err == nil {
		return readFault{}, moved, nil
	}
	fault := inspect(err, false)
	if fault.broken {
		return fault, nil, weburl.Fixed(op+" failed: the reader's error holds a nil *forgeapi.Error", nil)
	}
	if fe := fault.fe; fe != nil && fe.Code == forgeapi.CodeRepoRefStale {
		moved = fe.Moved
	}
	return fault, moved, nil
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

// walk stops at a page that names a move, since forgeapi answers a moved
// repository's list from its new home. It reads on past a page the reader's
// own page budget stopped, up to listPageCap pages: neither forge orders these
// lists by version, so the highest may sit on a later page. A page naming a
// cursor the walk already read cannot go on.
func walk[T any](ctx context.Context, list func(context.Context, ...forgeapi.ListOption) (forgeapi.Page[T], error)) ([]T, *forgeapi.Move, error) {
	var rows []T
	var after forgeapi.Cursor
	read := map[forgeapi.Cursor]bool{}
	for range listPageCap {
		read[after] = true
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
		case read[page.Next]:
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

// errHalfRead keeps a second read of a list from giving visit its first rows again.
const errHalfRead incompleteListError = "the version list was read in part before"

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

// failure is err, a failed read of f under ctx outside onRepo's attempts, as
// the engine returns it.
func (f *forge) failure(ctx context.Context, err error) error {
	if end := ctx.Err(); end != nil {
		return endedRead(f.name+" read", end)
	}
	fault, _, refused := f.judge(err, nil)
	if refused != nil {
		return refused
	}
	return f.render(err, fault)
}

// endedRead is a read whose ctx ended: it failed because ctx ended, whatever
// its error was, so only end stays under it.
func endedRead(op string, end error) error {
	if errors.Is(end, context.DeadlineExceeded) {
		return weburl.Fixed(op+" timed out", upstreamError{ErrUpstream, end})
	}
	return weburl.Fixed(op+" canceled", end)
}

// render is err, a live read's failure that judge accepted as fault, as the
// engine returns it. The text names the forge, then the error that decides
// the class, so a rate limit's message and its limit come from one error.
// forgeapi's validation code at a 2xx and answer_mismatch are ErrUpstream for
// the forge's own answers only: a credential source refused that attempt.
func (f *forge) render(err error, fault readFault) error {
	op := f.name + " read"
	switch {
	case fault.held != nil:
		return &forgeReadError{msg: op + ": " + fault.held.msg, cause: err, limit: fault.held.limit}
	case fault.limit != nil:
		limit := forgeRateLimit(fault.limit, time.Now())
		return &forgeReadError{msg: op + ": " + fault.limit.Error(), cause: err, limit: &limit}
	case fault.fe == nil && fault.deadline:
		return &forgeReadError{msg: op + " timed out", mark: ErrUpstream, cause: err}
	case fault.fe == nil:
		return &forgeReadError{msg: op + " failed", cause: err}
	}
	fe := fault.fe
	failed := &forgeReadError{
		msg: op + ": " + fe.Error(), cause: err, missing: fe.Status == http.StatusNotFound,
		signInRefused: fe.Kind == forgeapi.KindForbidden && fe.Status == http.StatusForbidden && !fe.Anonymous && !fe.Source,
	}
	unread := fe.Code == forgeapi.CodeValidation && fe.Status >= 200 && fe.Status < 300
	switch {
	case fe.Retryable, !fe.Source && (unread || fe.Code == forgeapi.CodeAnswerMismatch):
		failed.mark = ErrUpstream
	case fe.Status >= http.StatusInternalServerError:
		failed.mark = ErrUpstreamRefused
	}
	return failed
}

// forgeReadError is a failed forge read as the engine decided it, over an
// error the engine did not build. Its class and rate limit, read when the
// read failed, are what the engine's own reads of it and ForgeRateLimitOf
// answer; nothing under it is read again.
type forgeReadError struct {
	cause error
	mark  error
	limit *ForgeRateLimit
	msg   string
	// missing is a forge's 404.
	missing bool
	// signInRefused is a forge's refusal of the sign-in it was read with.
	signInRefused bool
}

var _ verdict.Decided = (*forgeReadError)(nil)

func (e *forgeReadError) Error() string        { return e.msg }
func (e *forgeReadError) Class() verdict.Class { return verdict.Mark(e.mark) }

func (e *forgeReadError) Unwrap() error {
	if e.mark != nil {
		return upstreamError{e.mark, e.cause}
	}
	return e.cause
}

// readFault is what inspect finds on an error tree.
type readFault struct {
	// fe is the first *forgeapi.Error, the one errors.As answers.
	fe *forgeapi.Error
	// held is the first engine verdict holding a rate limit, and limit the
	// first rate-limit *forgeapi.Error; whichever comes first is set.
	held  *forgeReadError
	limit *forgeapi.Error
	// broken is a nil first match, or a nil *forgeapi.Error node anywhere,
	// whose Unwrap dereferences it.
	broken   bool
	matched  bool
	deadline bool
}

// inspect walks err's tree once, depth first, in the order errors.As visits
// it. Every As method up to the first match shares one target, as errors.As
// shares it; each As after it gets a target of its own, as an errors.As
// started at its node would. An engine verdict is a leaf. With untilLimit the
// walk ends at the first rate limit. Otherwise it reads the whole tree, and
// only when it matched no forge error and no limit are its nodes asked for a
// deadline, as errors.Is matches one, so no Is method runs before an As.
func inspect(err error, untilLimit bool) readFault {
	var fault readFault
	var shared *forgeapi.Error
	var nodes []error
	verdict.Walk(err, func(node error) (stop, skip bool) {
		if d, ok := node.(verdict.Decided); ok {
			if held, ok := d.(*forgeReadError); ok {
				fault.noteVerdict(held)
			}
			return untilLimit && fault.limited(), true
		}
		nodes = append(nodes, node)
		slot := &shared
		if fault.matched {
			slot = new(*forgeapi.Error)
		}
		fe, matched, literal := candidate(node, slot)
		if matched {
			fault.note(fe, literal)
		}
		return untilLimit && fault.limited(), literal && fe == nil
	})
	if !untilLimit && !fault.matched && !fault.limited() {
		fault.deadline = slices.ContainsFunc(nodes, isDeadline)
	}
	return fault
}

// candidate is node's *forgeapi.Error as errors.As reads it: the node itself,
// literal, or what its As method answers into slot.
func candidate(node error, slot **forgeapi.Error) (fe *forgeapi.Error, matched, literal bool) {
	if fe, ok := node.(*forgeapi.Error); ok {
		return fe, true, true
	}
	if as, ok := node.(interface{ As(any) bool }); ok && as.As(slot) {
		return *slot, true, false
	}
	return nil, false, false
}

func isDeadline(err error) bool {
	is, ok := err.(interface{ Is(error) bool })
	return err == context.DeadlineExceeded || ok && is.Is(context.DeadlineExceeded)
}

func (fault *readFault) limited() bool { return fault.held != nil || fault.limit != nil }

func (fault *readFault) note(fe *forgeapi.Error, literal bool) {
	first := !fault.matched
	fault.matched = true
	switch {
	case fe == nil:
		fault.broken = fault.broken || first || literal
	case first:
		fault.fe = fe
	}
	if fe != nil && !fault.limited() && (fe.Kind == forgeapi.KindRateLimited || fe.Code == forgeapi.CodeReserveHeld) {
		fault.limit = fe
	}
}

func (fault *readFault) noteVerdict(v *forgeReadError) {
	if v.limit != nil && !fault.limited() {
		fault.held = v
	}
}

// ForgeRateLimitOf reads the forge rate limit behind err, reporting false when
// err holds none: the first, in the order errors.As walks err's tree, of an
// error the engine returned for a failed forge read, which answers with the
// limit the engine read when that read failed, or none, and is not read under,
// and a *forgeapi.Error of Kind KindRateLimited (the forge refused under a
// limit) or Code CodeReserveHeld (forgeapi held the read for its pool), whose
// ResetAt counts a RetryAfter from this call.
func ForgeRateLimitOf(err error) (ForgeRateLimit, bool) {
	switch fault := inspect(err, true); {
	case fault.held != nil:
		return *fault.held.limit, true
	case fault.limit != nil:
		return forgeRateLimit(fault.limit, time.Now()), true
	}
	return ForgeRateLimit{}, false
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
