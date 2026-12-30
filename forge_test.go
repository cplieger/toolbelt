package toolbelt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/httpclient/v2"
)

// restForge is a ForgeReader reading the REST routes of api.github.com and
// gitlab.com through client, so a fixture server answering those routes
// serves the engine's forge reads. A ListOption cannot be read outside
// forgeapi, so it pages each list in call order, which fits a walk from its
// first page: a full page of listPageSize rows names the next one.
type restForge struct {
	client *http.Client
	next   map[string]int
	mu     sync.Mutex
	gitlab bool
}

// testForges are the engine's forges reading through client as restForge does.
func testForges(client *http.Client) forges {
	log := slog.Default()
	return forges{
		github: newForge(forgeapi.FamilyGitHub, &restForge{client: client}, nil, log),
		gitlab: newForge(forgeapi.FamilyGitLab, &restForge{client: client, gitlab: true}, nil, log),
	}
}

func (f *restForge) repoURL(repo forgeapi.RepoRef) string {
	if f.gitlab {
		return "https://gitlab.com/api/v4/projects/" + url.PathEscape(repo.Selector)
	}
	return "https://api.github.com/repos/" + repo.Selector
}

// noClient answers every question with an error of its own, so that no test asks the
// real GitHub who built a file.
var noClient = sync.OnceValue(func() *forgeapi.Client {
	c, err := forgeapi.Open(context.Background(), forgeapi.Connection{WebBaseURL: "https://github.com", APIBaseURL: "https://api.github.com", Anonymous: true},
		forgeapi.WithLogger(slog.New(slog.DiscardHandler)), forgeapi.WithRetries(0), forgeapi.WithWireTransport(noWire{}))
	if err != nil {
		panic(err)
	}
	return c
})

type noWire struct{}

func (noWire) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no test reaches the network")
}

func (*restForge) ForgeClient() *forgeapi.Client { return noClient() }

func (*fakeForge) ForgeClient() *forgeapi.Client { return noClient() }

// get answers few of the codes forgeapi's clients give, so a test of the
// engine's failure classes reads through forgeapi's own fakes instead.
func (f *restForge) get(ctx context.Context, op, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := f.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &forgeapi.Error{Op: op, Code: forgeapi.CodeUnreachable, Kind: forgeapi.KindUpstream, Retryable: true}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return &forgeapi.Error{Op: op, Status: resp.StatusCode, Kind: forgeapi.KindNotFound}
	case resp.StatusCode != http.StatusOK:
		return &forgeapi.Error{Op: op, Status: resp.StatusCode, Kind: forgeapi.KindUpstream, Retryable: httpclient.IsRetryableStatus(resp.StatusCode)}
	}
	if json.NewDecoder(resp.Body).Decode(out) != nil {
		return &forgeapi.Error{Op: op, Status: resp.StatusCode, Kind: forgeapi.KindUpstream}
	}
	return nil
}

// page is the page number the next call of key asks for, from 1.
func (f *restForge) page(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.next == nil {
		f.next = map[string]int{}
	}
	f.next[key]++
	return f.next[key]
}

// done resets key's paging once a walk has read its last page.
func (f *restForge) done(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.next, key)
}

type restRelease struct {
	TagName    string `json:"tag_name"`
	Assets     json.RawMessage
	Draft      bool      `json:"draft"`
	Prerelease bool      `json:"prerelease"`
	Created    time.Time `json:"created_at"`
	Published  time.Time `json:"published_at"`
	Released   time.Time `json:"released_at"`
}

func (r *restRelease) release(gitlab bool) forgeapi.Release {
	out := forgeapi.Release{TagName: r.TagName, Draft: r.Draft, Prerelease: r.Prerelease, CreatedAt: r.Created, PublishedAt: r.Published}
	if gitlab {
		out.PublishedAt = r.Released
	}
	var files []struct {
		Updated time.Time `json:"updated_at"`
		Name    string    `json:"name"`
	}
	if gitlab {
		var links struct {
			Links json.RawMessage `json:"links"`
		}
		if json.Unmarshal(r.Assets, &links) == nil {
			_ = json.Unmarshal(links.Links, &files)
		}
	} else {
		_ = json.Unmarshal(r.Assets, &files)
	}
	for _, file := range files {
		out.Assets = append(out.Assets, forgeapi.Asset{Name: file.Name, UpdatedAt: file.Updated})
	}
	return out
}

func (f *restForge) LatestRelease(ctx context.Context, repo forgeapi.RepoRef) (forgeapi.Release, error) {
	var r restRelease
	if err := f.get(ctx, "LatestRelease", f.repoURL(repo)+"/releases/latest", &r); err != nil {
		return forgeapi.Release{}, err
	}
	return r.release(f.gitlab), nil
}

func (f *restForge) ReleaseByTag(ctx context.Context, repo forgeapi.RepoRef, tag string) (forgeapi.Release, error) {
	route := "/releases/tags/"
	if f.gitlab {
		route = "/releases/"
	}
	var r restRelease
	if err := f.get(ctx, "ReleaseByTag", f.repoURL(repo)+route+url.PathEscape(tag), &r); err != nil {
		return forgeapi.Release{}, err
	}
	return r.release(f.gitlab), nil
}

func (f *restForge) ListReleases(ctx context.Context, repo forgeapi.RepoRef, _ ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Release], error) {
	key := "releases " + repo.Selector
	var rows []restRelease
	n := f.page(key)
	err := f.get(ctx, "ListReleases", fmt.Sprintf("%s/releases?per_page=%d&page=%d", f.repoURL(repo), listPageSize, n), &rows)
	if err != nil {
		f.done(key)
		return forgeapi.Page[forgeapi.Release]{}, err
	}
	var page forgeapi.Page[forgeapi.Release]
	for i := range rows {
		page.Items = append(page.Items, rows[i].release(f.gitlab))
	}
	if len(rows) == listPageSize {
		page.Next = forgeapi.Cursor(strconv.Itoa(n + 1))
	} else {
		f.done(key)
	}
	return page, nil
}

func (f *restForge) ListTags(ctx context.Context, repo forgeapi.RepoRef, _ ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Tag], error) {
	key := "tags " + repo.Selector
	route := "/tags"
	if f.gitlab {
		route = "/repository/tags"
	}
	var rows []struct {
		Name string `json:"name"`
	}
	n := f.page(key)
	err := f.get(ctx, "ListTags", fmt.Sprintf("%s%s?per_page=%d&page=%d", f.repoURL(repo), route, listPageSize, n), &rows)
	if err != nil {
		f.done(key)
		return forgeapi.Page[forgeapi.Tag]{}, err
	}
	var page forgeapi.Page[forgeapi.Tag]
	for _, r := range rows {
		page.Items = append(page.Items, forgeapi.Tag{Name: r.Name})
	}
	if len(rows) == listPageSize {
		page.Next = forgeapi.Cursor(strconv.Itoa(n + 1))
	} else {
		f.done(key)
	}
	return page, nil
}

// fakeForge is a ForgeReader whose reads call its functions; a read whose
// function is nil fails the test that makes it.
type fakeForge struct {
	t        *testing.T
	latest   func(repo forgeapi.RepoRef) (forgeapi.Release, error)
	byTag    func(repo forgeapi.RepoRef, tag string) (forgeapi.Release, error)
	releases func(repo forgeapi.RepoRef) (forgeapi.Page[forgeapi.Release], error)
	tags     func(repo forgeapi.RepoRef) (forgeapi.Page[forgeapi.Tag], error)
	reads    atomic.Int32
}

func (f *fakeForge) unexpected(op string) error {
	f.t.Errorf("unexpected forge read %s", op)
	return errors.New("unexpected forge read " + op)
}

func (f *fakeForge) LatestRelease(_ context.Context, repo forgeapi.RepoRef) (forgeapi.Release, error) {
	f.reads.Add(1)
	if f.latest == nil {
		return forgeapi.Release{}, f.unexpected("LatestRelease")
	}
	return f.latest(repo)
}

func (f *fakeForge) ReleaseByTag(_ context.Context, repo forgeapi.RepoRef, tag string) (forgeapi.Release, error) {
	f.reads.Add(1)
	if f.byTag == nil {
		return forgeapi.Release{}, f.unexpected("ReleaseByTag")
	}
	return f.byTag(repo, tag)
}

func (f *fakeForge) ListReleases(_ context.Context, repo forgeapi.RepoRef, _ ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Release], error) {
	f.reads.Add(1)
	if f.releases == nil {
		return forgeapi.Page[forgeapi.Release]{}, f.unexpected("ListReleases")
	}
	return f.releases(repo)
}

func (f *fakeForge) ListTags(_ context.Context, repo forgeapi.RepoRef, _ ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Tag], error) {
	f.reads.Add(1)
	if f.tags == nil {
		return forgeapi.Page[forgeapi.Tag]{}, f.unexpected("ListTags")
	}
	return f.tags(repo)
}

// failingForge is a fakeForge whose every read answers err.
func failingForge(t *testing.T, err error) *fakeForge {
	return &fakeForge{
		t:      t,
		latest: func(forgeapi.RepoRef) (forgeapi.Release, error) { return forgeapi.Release{}, err },
		byTag:  func(forgeapi.RepoRef, string) (forgeapi.Release, error) { return forgeapi.Release{}, err },
		releases: func(forgeapi.RepoRef) (forgeapi.Page[forgeapi.Release], error) {
			return forgeapi.Page[forgeapi.Release]{}, err
		},
		tags: func(forgeapi.RepoRef) (forgeapi.Page[forgeapi.Tag], error) { return forgeapi.Page[forgeapi.Tag]{}, err },
	}
}

// primaryLimit is the refusal of an anonymous GitHub read whose hourly budget
// is spent until reset.
func primaryLimit(reset time.Time) *forgeapi.Error {
	return &forgeapi.Error{
		Op: "LatestRelease", Family: forgeapi.FamilyGitHub, Status: http.StatusForbidden, Anonymous: true,
		Kind: forgeapi.KindRateLimited, Retryable: true, Remaining: 0, Reset: reset, Pool: "core",
	}
}

// asOnly is an adapter error that exposes its *forgeapi.Error only through an
// As method, as errors.As reads one.
type asOnly struct{ fe *forgeapi.Error }

func (e asOnly) Error() string { return "adapter: " + e.fe.Error() }

func (e asOnly) As(target any) bool {
	if p, ok := target.(**forgeapi.Error); ok {
		*p = e.fe
		return true
	}
	return false
}

// asDeclines is an adapter error whose As writes a candidate and declines it,
// which errors.As does not count as a match.
type asDeclines struct{ fe *forgeapi.Error }

func (asDeclines) Error() string { return "adapter" }

func (e asDeclines) As(target any) bool {
	if p, ok := target.(**forgeapi.Error); ok {
		*p = e.fe
	}
	return false
}

// asNilOverCandidate answers fe into an empty target and nil over a
// candidate an earlier As wrote: errors.As shares its target.
type asNilOverCandidate struct{ fe *forgeapi.Error }

func (asNilOverCandidate) Error() string { return "adapter" }

func (e asNilOverCandidate) As(target any) bool {
	p, ok := target.(**forgeapi.Error)
	if ok {
		if *p == nil {
			*p = e.fe
		} else {
			*p = nil
		}
	}
	return ok
}

// asValidOverCandidate answers fe over a candidate an earlier As wrote and
// nil into an empty target.
type asValidOverCandidate struct{ fe *forgeapi.Error }

func (asValidOverCandidate) Error() string { return "adapter" }

func (e asValidOverCandidate) As(target any) bool {
	p, ok := target.(**forgeapi.Error)
	if ok {
		if *p != nil {
			*p = e.fe
		} else {
			*p = nil
		}
	}
	return ok
}

// asRecordsTarget declines and records the target it was handed.
type asRecordsTarget struct{ seen *any }

func (asRecordsTarget) Error() string { return "adapter" }

func (e asRecordsTarget) As(target any) bool {
	*e.seen = target
	return false
}

// asLimitInANewTarget answers fe only into a target other than the one seen.
type asLimitInANewTarget struct {
	seen *any
	fe   *forgeapi.Error
}

func (asLimitInANewTarget) Error() string { return "adapter" }

func (e asLimitInANewTarget) As(target any) bool {
	p, ok := target.(**forgeapi.Error)
	if !ok || target == *e.seen {
		return false
	}
	*p = e.fe
	return true
}

func TestForgeRateLimitOf_TakesTheFirstRateLimitOnTheTree(t *testing.T) {
	reset := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	limit := primaryLimit(reset)
	held := &forgeapi.Error{Code: forgeapi.CodeReserveHeld, Kind: forgeapi.KindDeferred, Family: forgeapi.FamilyGitLab, Reset: reset, Remaining: 3}
	notFound := &forgeapi.Error{Kind: forgeapi.KindNotFound, Status: http.StatusNotFound, Family: forgeapi.FamilyGitHub}
	pollHeld := &forgeapi.Error{Code: forgeapi.CodePollIntervalHeld, Kind: forgeapi.KindDeferred, RetryAfter: time.Minute}
	gitlabLimit := &forgeapi.Error{Kind: forgeapi.KindRateLimited, Family: forgeapi.FamilyGitLab, Reset: reset}
	var seen any
	for name, tc := range map[string]struct {
		err  error
		want ForgeRateLimit
		ok   bool
	}{
		"a refusal under a limit":      {err: limit, want: ForgeRateLimit{Family: "github", ResetAt: UnixMillis(reset.UnixMilli())}, ok: true},
		"a hold forgeapi made":         {err: held, want: ForgeRateLimit{Family: "gitlab", ResetAt: UnixMillis(reset.UnixMilli()), Authenticated: true}, ok: true},
		"a limit an adapter wrapped":   {err: fmt.Errorf("adapter: %w", limit), want: ForgeRateLimit{Family: "github", ResetAt: UnixMillis(reset.UnixMilli())}, ok: true},
		"a limit behind another error": {err: errors.Join(notFound, limit), want: ForgeRateLimit{Family: "github", ResetAt: UnixMillis(reset.UnixMilli())}, ok: true},
		"a limit under a refusal of another kind": {
			err:  &forgeapi.Error{Code: forgeapi.CodeAttemptRefused, Refusal: limit},
			want: ForgeRateLimit{Family: "github", ResetAt: UnixMillis(reset.UnixMilli())}, ok: true,
		},
		"a limit an adapter's As exposes": {err: asOnly{limit}, want: ForgeRateLimit{Family: "github", ResetAt: UnixMillis(reset.UnixMilli())}, ok: true},
		"the first limit, not the engine's later one": {
			err:  errors.Join(limit, &forgeReadError{msg: limit.Error(), cause: limit, limit: &ForgeRateLimit{Family: "gitlab"}}),
			want: ForgeRateLimit{Family: "github", ResetAt: UnixMillis(reset.UnixMilli())}, ok: true,
		},
		"an engine verdict without a limit settles only its own branch": {
			err:  errors.Join(&forgeReadError{msg: "GitLab read failed", cause: gitlabLimit}, limit),
			want: ForgeRateLimit{Family: "github", ResetAt: UnixMillis(reset.UnixMilli())}, ok: true,
		},
		"a limit an As answers after the first match, past a declined write": {
			err:  errors.Join(notFound, asDeclines{notFound}, asNilOverCandidate{limit}),
			want: ForgeRateLimit{Family: "github", ResetAt: UnixMillis(reset.UnixMilli())}, ok: true,
		},
		"a limit an As answers into a target of its own after the first match": {
			err:  errors.Join(notFound, asRecordsTarget{&seen}, asLimitInANewTarget{&seen, limit}),
			want: ForgeRateLimit{Family: "github", ResetAt: UnixMillis(reset.UnixMilli())}, ok: true,
		},
		"an As that declines is no match":  {err: asDeclines{limit}},
		"a poll-interval hold is no limit": {err: pollHeld},
		"a refusal of another kind":        {err: notFound},
		"no forgeapi error":                {err: errors.New("boom")},
		"nil":                              {},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := ForgeRateLimitOf(tc.err)
			if ok != tc.ok || got != tc.want {
				t.Errorf("ForgeRateLimitOf(%v) = %+v, %v; want %+v, %v", tc.err, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestForgeRateLimitOf_ResetAt(t *testing.T) {
	now := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	reset := now.Add(40 * time.Minute)
	ms := func(t time.Time) UnixMillis { return UnixMillis(t.UnixMilli()) }
	for name, tc := range map[string]struct {
		err  forgeapi.Error
		want UnixMillis
	}{
		"a spent budget resets at its reset": {
			err: forgeapi.Error{Kind: forgeapi.KindRateLimited, Remaining: 0, Reset: reset}, want: ms(reset),
		},
		"a spent budget waits for a later Retry-After": {
			err: forgeapi.Error{Kind: forgeapi.KindRateLimited, Remaining: 0, Reset: reset, RetryAfter: time.Hour}, want: ms(now.Add(time.Hour)),
		},
		"an unspent budget waits for Retry-After, not the reset": {
			err: forgeapi.Error{Kind: forgeapi.KindRateLimited, Remaining: 12, Reset: reset, RetryAfter: 5 * time.Minute, Secondary: true}, want: ms(now.Add(5 * time.Minute)),
		},
		"an unspent budget naming no time waits a minute": {
			err: forgeapi.Error{Kind: forgeapi.KindRateLimited, Remaining: forgeapi.BudgetRemainingUnknown, Reset: reset}, want: ms(now.Add(time.Minute)),
		},
		"a spent budget naming no time names none": {
			err: forgeapi.Error{Kind: forgeapi.KindRateLimited, Remaining: 0},
		},
		"a hold resets at the hold's end": {
			err: forgeapi.Error{Code: forgeapi.CodeReserveHeld, Kind: forgeapi.KindDeferred, Remaining: 30, Reset: reset, RetryAfter: time.Hour}, want: ms(reset),
		},
		"a hold naming no end follows the budget rule": {
			err: forgeapi.Error{Code: forgeapi.CodeReserveHeld, Kind: forgeapi.KindDeferred, Remaining: 30}, want: ms(now.Add(time.Minute)),
		},
		"a hold ending within the epoch's first millisecond names no end": {
			err: forgeapi.Error{Code: forgeapi.CodeReserveHeld, Kind: forgeapi.KindDeferred, Remaining: 30, Reset: time.UnixMilli(0).Add(500 * time.Microsecond)}, want: ms(now.Add(time.Minute)),
		},
		"a reset inside the wire's last millisecond is kept": {
			err: forgeapi.Error{Kind: forgeapi.KindRateLimited, Remaining: 0, Reset: time.UnixMilli(9007199254740991).Add(time.Nanosecond)}, want: 9007199254740991,
		},
		// Its UnixMilli wraps past int64 to 384, a value the wire would carry.
		"a reset UnixMilli cannot convert counts as none": {
			err: forgeapi.Error{Kind: forgeapi.KindRateLimited, Remaining: 0, Reset: time.Unix(18446744073709552, 0)},
		},
		"a reset past what UnixMillis holds counts as none": {
			err: forgeapi.Error{Kind: forgeapi.KindRateLimited, Remaining: 0, Reset: time.UnixMilli(9007199254740991 + 1)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := forgeRateLimit(&tc.err, now).ResetAt; got != tc.want {
				t.Errorf("reset_at = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestForgeRateLimit_IsReadWhenTheReadFails pins that every reader of an
// engine error sees the limit as it stood at the failure: a RetryAfter counted
// again at each read would move reset_at on every view of one failed job.
func TestForgeRateLimit_IsReadWhenTheReadFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newForge(forgeapi.FamilyGitHub, failingForge(t, &forgeapi.Error{
			Kind: forgeapi.KindRateLimited, Family: forgeapi.FamilyGitHub, Remaining: 7, RetryAfter: time.Hour, Secondary: true,
		}), nil, slog.Default())
		_, err := f.latestRelease(t.Context(), "o/r")
		first, ok := ForgeRateLimitOf(err)
		want := ForgeRateLimit{Family: "github", ResetAt: UnixMillis(time.Now().Add(time.Hour).UnixMilli()), Authenticated: true, Secondary: true}
		if !ok || first != want {
			t.Fatalf("ForgeRateLimitOf(latestRelease's error %v) = %+v, %v; want %+v", err, first, ok, want)
		}
		time.Sleep(time.Minute)
		if again, _ := ForgeRateLimitOf(err); again != first {
			t.Errorf("ForgeRateLimitOf a minute later = %+v, want %+v, the limit read at the failure", again, first)
		}
	})
}

func TestForgeFailure_ClassesByForgeapisWord(t *testing.T) {
	adapterErr := errors.New("adapter lost its session for token SECRET-MARK")
	for name, tc := range map[string]struct {
		err      error
		mark     error
		text     string
		recovers error
	}{
		"a retryable failure":   {err: &forgeapi.Error{Op: "ListTags", Code: forgeapi.CodeUnreachable, Kind: forgeapi.KindUpstream, Retryable: true}, mark: ErrUpstream, text: "GitHub read: ListTags: " + forgeapi.CodeUnreachable},
		"a 5xx no retry clears": {err: &forgeapi.Error{Op: "ListTags", Status: http.StatusNotImplemented, Kind: forgeapi.KindUpstream}, mark: ErrUpstreamRefused, text: "GitHub read: ListTags (status 501)"},
		"not found":             {err: &forgeapi.Error{Op: "LatestRelease", Status: http.StatusNotFound, Kind: forgeapi.KindNotFound}, text: "GitHub read: LatestRelease (status 404)"},
		"a repository with no release, answered 200": {err: &forgeapi.Error{Op: "LatestRelease", Status: http.StatusOK, Kind: forgeapi.KindNotFound}, text: "GitHub read: LatestRelease (status 200)"},
		"an answer naming another resource": {
			err: &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeAnswerMismatch, Status: http.StatusOK, Kind: forgeapi.KindUpstream}, mark: ErrUpstream,
			text: "GitHub read: LatestRelease: " + forgeapi.CodeAnswerMismatch + " (status 200)",
		},
		"a 2xx forgeapi could not read": {
			err: &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeValidation, Status: http.StatusOK, Kind: forgeapi.KindUpstream}, mark: ErrUpstream,
			text: "GitHub read: LatestRelease: " + forgeapi.CodeValidation + " (status 200)",
		},
		"a credential source's refusal of an unreadable 2xx": {
			err:  &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeValidation, Status: http.StatusOK, Kind: forgeapi.KindUpstream, Source: true},
			text: "GitHub read: LatestRelease: " + forgeapi.CodeValidation + " (status 200)",
		},
		"a credential source's answer naming another resource": {
			err:  &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeAnswerMismatch, Status: http.StatusOK, Kind: forgeapi.KindUpstream, Source: true},
			text: "GitHub read: LatestRelease: " + forgeapi.CodeAnswerMismatch + " (status 200)",
		},
		"a credential source's own cancellation": {
			err: &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeSourceFailed, Kind: forgeapi.KindTransient, Retryable: true, Source: true, Refusal: context.Canceled}, mark: ErrUpstream,
			text: "GitHub read: LatestRelease: " + forgeapi.CodeSourceFailed,
		},
		"an answer over forgeapi's bound": {
			err:  &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeResponseTooLarge, Status: http.StatusOK, Kind: forgeapi.KindUpstream},
			text: "GitHub read: LatestRelease: " + forgeapi.CodeResponseTooLarge + " (status 200)",
		},
		"a proxy refusal": {err: &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeProxyRefused, Kind: forgeapi.KindUpstream}, text: "GitHub read: LatestRelease: " + forgeapi.CodeProxyRefused},
		"a refusal holding a cancellation": {
			err:  &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeAttemptRefused, Refusal: context.Canceled},
			text: "GitHub read: LatestRelease: " + forgeapi.CodeAttemptRefused,
		},
		"an adapter's own cancellation": {err: fmt.Errorf("adapter: %w", context.Canceled), text: "GitHub read failed", recovers: context.Canceled},
		"a reader's own deadline":       {err: context.DeadlineExceeded, mark: ErrUpstream, text: "GitHub read timed out", recovers: context.DeadlineExceeded},
		"a reader's wrapped deadline":   {err: fmt.Errorf("adapter: %w", context.DeadlineExceeded), mark: ErrUpstream, text: "GitHub read timed out", recovers: context.DeadlineExceeded},
		"a deadline by its Is method":   {err: deadlineByIs{}, mark: ErrUpstream, text: "GitHub read timed out", recovers: context.DeadlineExceeded},
		"a refusal holding a deadline": {
			err:  &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeOutcomeUnknown, Refusal: context.DeadlineExceeded},
			text: "GitHub read: LatestRelease: " + forgeapi.CodeOutcomeUnknown,
		},
		"an adapter's own error":       {err: adapterErr, text: "GitHub read failed", recovers: adapterErr},
		"an adapter's wrapped refusal": {err: fmt.Errorf("adapter: %w", &forgeapi.Error{Op: "ListTags", Kind: forgeapi.KindNotFound, Status: 404}), text: "GitHub read: ListTags (status 404)"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newForge(forgeapi.FamilyGitHub, failingForge(t, tc.err), nil, slog.Default())
			_, err := f.latestRelease(t.Context(), "o/r")
			if err == nil || err.Error() != tc.text {
				t.Errorf("error = %v, want %q", err, tc.text)
			}
			for _, m := range []error{ErrUpstream, ErrUpstreamRefused} {
				if errors.Is(err, m) != (m == tc.mark) {
					t.Errorf("errors.Is(%v, %v) = %v, want %v", err, m, m != tc.mark, m == tc.mark)
				}
			}
			if _, ok := ForgeRateLimitOf(err); ok {
				t.Errorf("ForgeRateLimitOf(%v) = true, want no rate limit", err)
			}
			if tc.recovers != nil && !errors.Is(err, tc.recovers) {
				t.Errorf("errors.Is(%v, the adapter's error) = false, want the reader's error reachable", err)
			}
		})
	}
}

func TestForgeFailure_AnEndedReadReadsAsItsContextEnded(t *testing.T) {
	adapterErr := errors.New("adapter SECRET-MARK")
	var nilFE *forgeapi.Error
	answers := map[string]error{
		"a rate limit":                            primaryLimit(time.Date(2026, 12, 21, 6, 0, 0, 0, time.UTC)),
		"a held read":                             &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeReserveHeld, Kind: forgeapi.KindDeferred, Reset: time.Date(2026, 12, 21, 6, 0, 0, 0, time.UTC), Remaining: 4},
		"a cancellation":                          context.Canceled,
		"a deadline":                              fmt.Errorf("adapter: %w", context.DeadlineExceeded),
		"an adapter's own error":                  adapterErr,
		"a refusal holding a cancellation":        &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeAttemptRefused, Refusal: context.Canceled},
		"a credential source's cancellation":      &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeSourceFailed, Kind: forgeapi.KindTransient, Retryable: true, Source: true, Refusal: context.Canceled},
		"a 5xx no retry clears":                   &forgeapi.Error{Op: "LatestRelease", Status: http.StatusNotImplemented, Kind: forgeapi.KindUpstream},
		"a move whose new home was not looked up": &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeRepoRefStale, Kind: forgeapi.KindMoved, Moved: movedRepo(forgeapi.FamilyGitHub, "")},
		"a nil *forgeapi.Error":                   nilFE,
	}
	for name, end := range map[string]struct {
		ctx       func(context.Context) (context.Context, context.CancelFunc)
		text      string
		is, isNot error
	}{
		"cancelled": {ctx: context.WithCancel, text: "GitHub read canceled", is: context.Canceled, isNot: context.DeadlineExceeded},
		"past its deadline": {
			ctx: func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithDeadline(ctx, time.Unix(1, 0))
			},
			text: "GitHub read timed out", is: context.DeadlineExceeded, isNot: context.Canceled,
		},
	} {
		ctx, cancel := end.ctx(t.Context())
		cancel()
		for answer, answerErr := range answers {
			for _, list := range []bool{false, true} {
				f := newForge(forgeapi.FamilyGitHub, failingForge(t, answerErr), nil, slog.Default())
				var err error
				if list {
					_, err = f.tags(ctx, "o/r")
				} else {
					_, err = f.latestRelease(ctx, "o/r")
				}
				timedOut := errors.Is(end.is, context.DeadlineExceeded)
				if err == nil || err.Error() != end.text || !errors.Is(err, end.is) || errors.Is(err, ErrUpstream) != timedOut || errors.Is(err, ErrUpstreamRefused) {
					t.Errorf("%s, list %v, reader answering %s = %v; want %q over %v, ErrUpstream %v", name, list, answer, err, end.text, end.is, timedOut)
				}
				if _, ok := ForgeRateLimitOf(err); ok || errors.Is(err, adapterErr) || errors.Is(err, nilFE) || errors.Is(err, end.isNot) {
					t.Errorf("%s, list %v, reader answering %s: the reader's error is still under %v", name, list, answer, err)
				}
				if fe, ok := errors.AsType[*forgeapi.Error](err); ok {
					t.Errorf("%s, list %v, reader answering %s: errors.As reaches %v", name, list, answer, fe)
				}
			}
		}
		f := newForge(forgeapi.FamilyGitHub, &fakeForge{t: t, latest: func(forgeapi.RepoRef) (forgeapi.Release, error) {
			return forgeapi.Release{TagName: "v1.2.3"}, nil
		}}, nil, slog.Default())
		if rel, err := f.latestRelease(ctx, "o/r"); err != nil || rel.TagName != "v1.2.3" {
			t.Errorf("%s: a read that succeeds = %q, %v; want its release", name, rel.TagName, err)
		}
	}
}

func TestForgeFailure_AReadThatEndsWhileItRunsReadsAsEnded(t *testing.T) {
	stale := func(m *forgeapi.Move) error {
		return &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeRepoRefStale, Kind: forgeapi.KindMoved, Moved: m}
	}
	moved := movedRepo(forgeapi.FamilyGitHub, "new/r")
	atNewHome := &forgeapi.Error{Op: "LatestRelease", Status: http.StatusNotImplemented, Kind: forgeapi.KindUpstream}
	adapterErr := errors.New("adapter lost its session")
	for name, tc := range map[string]struct {
		latest func(cancel func(), repo forgeapi.RepoRef) (forgeapi.Release, error)
		tags   func(cancel func(), repo forgeapi.RepoRef) (forgeapi.Page[forgeapi.Tag], error)
		reads  int32
		warned int
	}{
		"a move met as the read ends is not followed": {
			latest: func(cancel func(), _ forgeapi.RepoRef) (forgeapi.Release, error) {
				cancel()
				return forgeapi.Release{}, stale(moved)
			},
			tags: func(cancel func(), _ forgeapi.RepoRef) (forgeapi.Page[forgeapi.Tag], error) {
				cancel()
				return forgeapi.Page[forgeapi.Tag]{Items: []forgeapi.Tag{{Name: "v1.0.0"}}, Moved: moved}, nil
			},
			reads: 2,
		},
		"a read at the new home that fails as the read ends": {
			latest: func(cancel func(), repo forgeapi.RepoRef) (forgeapi.Release, error) {
				if repo.Selector == "old/r" {
					return forgeapi.Release{}, stale(moved)
				}
				cancel()
				return forgeapi.Release{}, atNewHome
			},
			tags: func(cancel func(), repo forgeapi.RepoRef) (forgeapi.Page[forgeapi.Tag], error) {
				if repo.Selector == "old/r" {
					return forgeapi.Page[forgeapi.Tag]{Items: []forgeapi.Tag{{Name: "v1.0.0"}}, Moved: moved}, nil
				}
				cancel()
				return forgeapi.Page[forgeapi.Tag]{}, adapterErr
			},
			reads: 4, warned: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fake := &fakeForge{
				t:      t,
				latest: func(repo forgeapi.RepoRef) (forgeapi.Release, error) { return tc.latest(cancel, repo) },
				tags:   func(repo forgeapi.RepoRef) (forgeapi.Page[forgeapi.Tag], error) { return tc.tags(cancel, repo) },
			}
			logger, rec := capture.New()
			f := newForge(forgeapi.FamilyGitHub, fake, nil, logger)
			_, single := f.latestRelease(ctx, "old/r")
			ctx, cancel = context.WithCancel(t.Context())
			defer cancel()
			_, list := f.tags(ctx, "old/r")
			for _, err := range []error{single, list} {
				if err == nil || err.Error() != "GitHub read canceled" || !errors.Is(err, context.Canceled) || errors.Is(err, ErrUpstream) || errors.Is(err, ErrUpstreamRefused) || errors.Is(err, atNewHome) || errors.Is(err, adapterErr) {
					t.Errorf("a read that ended while it ran = %v, want %q and nothing of the reader's error", err, "GitHub read canceled")
				}
			}
			if n := fake.reads.Load(); n != tc.reads || movedWarnings(rec) != tc.warned {
				t.Errorf("%d reads and %d move warnings, want %d and %d", n, movedWarnings(rec), tc.reads, tc.warned)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f := newForge(forgeapi.FamilyGitHub, &fakeForge{t: t}, nil, slog.Default())
	if _, err := f.latestRelease(ctx, "o/r?x"); err == nil || err.Error() != "GitHub read canceled" {
		t.Errorf("a refused repository path once the read ended = %v, want %q", err, "GitHub read canceled")
	}
}

func TestForgeFailure_ANilForgeErrorIsRefused(t *testing.T) {
	var nilFE *forgeapi.Error
	const want = "GitHub read failed: the reader's error holds a nil *forgeapi.Error"
	notFound := &forgeapi.Error{Op: "LatestRelease", Status: http.StatusNotFound, Kind: forgeapi.KindNotFound}
	for name, answer := range map[string]error{
		"bare":                       nilFE,
		"wrapped":                    fmt.Errorf("adapter: %w", nilFE),
		"joined after a refusal":     errors.Join(notFound, nilFE),
		"a refusal's own cause":      &forgeapi.Error{Op: "LatestRelease", Status: http.StatusNotFound, Kind: forgeapi.KindNotFound, Refusal: nilFE},
		"through an As method":       asOnly{},
		"through a shared As target": errors.Join(asDeclines{fe: notFound}, asNilOverCandidate{fe: notFound}),
	} {
		for _, list := range []bool{false, true} {
			f := newForge(forgeapi.FamilyGitHub, failingForge(t, answer), nil, slog.Default())
			var err error
			if list {
				_, err = f.tags(t.Context(), "o/r")
			} else {
				_, err = f.latestRelease(t.Context(), "o/r")
			}
			if err == nil || err.Error() != want || errors.Is(err, ErrUpstream) || errors.Is(err, ErrUpstreamRefused) || errors.Unwrap(err) != nil {
				t.Errorf("%s, list %v = %v, want %q holding no cause", name, list, err, want)
			}
		}
	}
	reset := time.Date(2026, 12, 21, 6, 0, 0, 0, time.UTC)
	if rl, ok := ForgeRateLimitOf(errors.Join(nilFE, primaryLimit(reset))); !ok || rl.ResetAt != UnixMillis(reset.UnixMilli()) {
		t.Errorf("ForgeRateLimitOf past a nil *forgeapi.Error = %+v, %v; want the limit after it", rl, ok)
	}
}

// movedRepo is the refusal forgeapi answers a single read of a repository
// that moved to sel.
func movedRepo(family forgeapi.Family, sel string) *forgeapi.Move {
	if sel == "" {
		return &forgeapi.Move{ForgeID: 7}
	}
	return &forgeapi.Move{ForgeID: 7, To: &forgeapi.Repository{Ref: forgeapi.RepoRef{Family: family, Selector: sel}}}
}

// movedWarnings counts the move warnings rec holds at WARN.
func movedWarnings(rec *capture.Recorder) int {
	n := 0
	for _, r := range rec.Records() {
		if r.Level == slog.LevelWarn && strings.Contains(r.Message, "a forge repository moved") {
			n++
		}
	}
	return n
}

func TestAMovedRepositoryIsReadOnceAtItsNewHome(t *testing.T) {
	stale := func(m *forgeapi.Move) error {
		return &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeRepoRefStale, Kind: forgeapi.KindMoved, Moved: m}
	}
	for name, tc := range map[string]struct {
		moves map[string]*forgeapi.Move
		want  string
		reads []string
	}{
		"a move is followed once": {
			moves: map[string]*forgeapi.Move{"old/r": movedRepo(forgeapi.FamilyGitHub, "new/r")},
			want:  "v2.0.0", reads: []string{"old/r", "new/r"},
		},
		"a second move fails the read": {
			moves: map[string]*forgeapi.Move{"old/r": movedRepo(forgeapi.FamilyGitHub, "new/r"), "new/r": movedRepo(forgeapi.FamilyGitHub, "newer/r")},
			reads: []string{"old/r", "new/r"},
		},
		"a move the forge names no home for fails the read": {
			moves: map[string]*forgeapi.Move{"old/r": movedRepo(forgeapi.FamilyGitHub, "")},
			reads: []string{"old/r"},
		},
		"a new home the path rules refuse fails the read": {
			moves: map[string]*forgeapi.Move{"old/r": movedRepo(forgeapi.FamilyGitHub, "new/r?x")},
			reads: []string{"old/r"},
		},
		"a move to another forge fails the read": {
			moves: map[string]*forgeapi.Move{"old/r": movedRepo(forgeapi.FamilyGitLab, "new/r")},
			reads: []string{"old/r"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, list := range []bool{false, true} {
				var mu sync.Mutex
				var reads []string
				read := func(repo forgeapi.RepoRef) *forgeapi.Move {
					mu.Lock()
					defer mu.Unlock()
					reads = append(reads, repo.Selector)
					return tc.moves[repo.Selector]
				}
				fake := &fakeForge{
					t: t,
					latest: func(repo forgeapi.RepoRef) (forgeapi.Release, error) {
						if m := read(repo); m != nil {
							return forgeapi.Release{}, stale(m)
						}
						return forgeapi.Release{TagName: "v2.0.0"}, nil
					},
					tags: func(repo forgeapi.RepoRef) (forgeapi.Page[forgeapi.Tag], error) {
						if m := read(repo); m != nil {
							return forgeapi.Page[forgeapi.Tag]{Items: []forgeapi.Tag{{Name: "v9.9.9"}}, Moved: m}, nil
						}
						return forgeapi.Page[forgeapi.Tag]{Items: []forgeapi.Tag{{Name: "v2.0.0"}}}, nil
					},
				}
				logger, rec := capture.New()
				f := newForge(forgeapi.FamilyGitHub, fake, nil, logger)
				var got string
				var err error
				if list {
					var tags []forgeapi.Tag
					if tags, err = f.tags(t.Context(), "old/r"); err == nil {
						got = tags[0].Name
					}
				} else {
					var rel forgeapi.Release
					rel, err = f.latestRelease(t.Context(), "old/r")
					got = rel.TagName
				}
				if tc.want != "" && (err != nil || got != tc.want) {
					t.Errorf("list %v: read = %q, %v; want %q from the new home", list, got, err, tc.want)
				}
				if tc.want == "" && err == nil {
					t.Errorf("list %v: read = %q, want a failure", list, got)
				}
				if strings.Join(reads, " ") != strings.Join(tc.reads, " ") {
					t.Errorf("list %v: reads = %v, want %v", list, reads, tc.reads)
				}
				warnings := movedWarnings(rec)
				warned := strings.Contains(logged(rec), "repository=old/r") && strings.Contains(logged(rec), "moved_to=new/r")
				if followed := len(tc.reads) > 1; warned != followed || warnings != len(tc.reads)-1 {
					t.Errorf("list %v: %d warnings, naming both homes %v; want one exactly when the move is followed; logs:\n%s", list, warnings, warned, logged(rec))
				}
			}
		})
	}
}

// TestWalk_GoesOnPastTheReadersPageBudget pins which pages a walk reads past:
// a page that names a Next the walk has not read, marked or not by forgeapi's
// page budget, which keeps its rows. A capped page with no rows that cannot
// go on is forgeapi's answer for a budget that admits no page.
func TestWalk_GoesOnPastTheReadersPageBudget(t *testing.T) {
	page := func(tag string, next forgeapi.Cursor, reason forgeapi.PartialReason) forgeapi.Page[forgeapi.Tag] {
		p := forgeapi.Page[forgeapi.Tag]{Items: []forgeapi.Tag{{Name: tag}}, Next: next}
		if reason != forgeapi.PartialUnknown {
			p.Partial = &forgeapi.Partial{Reason: reason}
		}
		return p
	}
	empty := func(next forgeapi.Cursor) forgeapi.Page[forgeapi.Tag] {
		return forgeapi.Page[forgeapi.Tag]{Next: next, Partial: &forgeapi.Partial{Reason: forgeapi.PartialPaginationCap}}
	}
	const (
		noPage  = "the reader's list page budget lets no further page of the version list be read: allow it at least one list page"
		stalled = "the forge named no new page to continue the version list from"
		sso     = "GitHub withheld the rows of an organization whose single sign-on the credential is not authorized for: authorize the credential for it"
		window  = "the forge answered only part of the version list (result_window)"
		pastCap = "the version list runs past the page cap"
	)
	budget, none := forgeapi.PartialPaginationCap, forgeapi.PartialUnknown
	for name, tc := range map[string]struct {
		want  string
		pages []forgeapi.Page[forgeapi.Tag]
		rows  string
	}{
		"a page the budget stopped goes on from its Next": {
			pages: []forgeapi.Page[forgeapi.Tag]{page("v1.0.0", "p2", budget), page("v2.0.0", "p3", budget), page("v3.0.0", "", none)},
			rows:  "v1.0.0 v2.0.0 v3.0.0",
		},
		"an empty page the budget stopped goes on from its Next": {pages: []forgeapi.Page[forgeapi.Tag]{empty("p2"), page("v1.0.0", "", none)}, rows: "v1.0.0"},
		"a capped page naming the cursor it was read at":         {pages: []forgeapi.Page[forgeapi.Tag]{page("v1.0.0", "p2", none), page("v2.0.0", "p2", budget)}, want: stalled},
		"a capped page with no Next":                             {pages: []forgeapi.Page[forgeapi.Tag]{page("v1.0.0", "", budget)}, want: stalled},
		"a page naming the cursor it was read at":                {pages: []forgeapi.Page[forgeapi.Tag]{page("v1.0.0", "p2", none), page("v2.0.0", "p2", none)}, want: stalled},
		"a page naming a cursor read before":                     {pages: []forgeapi.Page[forgeapi.Tag]{page("v1.0.0", "p2", none), page("v2.0.0", "p3", none), page("v3.0.0", "p2", none)}, want: stalled},
		"a budget that admits no page":                           {pages: []forgeapi.Page[forgeapi.Tag]{empty("p1"), empty("p1")}, want: noPage},
		"a budget that admits no page, answered with no Next":    {pages: []forgeapi.Page[forgeapi.Tag]{empty("")}, want: noPage},
		"rows GitHub withheld under single sign-on":              {pages: []forgeapi.Page[forgeapi.Tag]{page("v1.0.0", "p2", forgeapi.PartialSSOWithheld)}, want: sso},
		"rows no continuation reaches":                           {pages: []forgeapi.Page[forgeapi.Tag]{page("v1.0.0", "", forgeapi.PartialResultWindow)}, want: window},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			list := func(context.Context, ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Tag], error) {
				calls++
				if calls > len(tc.pages) {
					t.Fatalf("read %d, past the %d pages served", calls, len(tc.pages))
				}
				return tc.pages[calls-1], nil
			}
			rows, _, err := walk(t.Context(), list)
			got := ""
			if err != nil {
				got = err.Error()
			}
			names := make([]string, len(rows))
			for i, r := range rows {
				names[i] = r.Name
			}
			if got != tc.want || strings.Join(names, " ") != tc.rows || calls != len(tc.pages) {
				t.Errorf("walk = %v, %q after %d reads; want [%s], %q after %d", names, got, calls, tc.rows, tc.want, len(tc.pages))
			}
		})
	}
	calls := 0
	endless := func(context.Context, ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Tag], error) {
		calls++
		return page(fmt.Sprintf("v%d.0.0", calls), forgeapi.Cursor(fmt.Sprintf("p%d", calls+1)), budget), nil
	}
	if rows, _, err := walk(t.Context(), endless); err == nil || err.Error() != pastCap || calls != 20 || len(rows) != 0 {
		t.Errorf("walk of an endless list = %d rows, %v after %d pages; want no rows and %q after the 20 the docs state", len(rows), err, calls, pastCap)
	}
}

// TestWalk_AnIncompleteListNamesWhy pins the text each incomplete walk fails
// its read with, a fixed reason per cause.
func TestWalk_AnIncompleteListNamesWhy(t *testing.T) {
	for reason, want := range map[forgeapi.PartialReason]string{
		forgeapi.PartialPaginationCap: "GitHub read: the reader's list page budget lets no further page of the version list be read: allow it at least one list page",
		forgeapi.PartialSSOWithheld:   "GitHub read: GitHub withheld the rows of an organization whose single sign-on the credential is not authorized for: authorize the credential for it",
		forgeapi.PartialResultWindow:  "GitHub read: the forge answered only part of the version list (result_window)",
	} {
		f := newForge(forgeapi.FamilyGitHub, &fakeForge{t: t, tags: func(forgeapi.RepoRef) (forgeapi.Page[forgeapi.Tag], error) {
			return forgeapi.Page[forgeapi.Tag]{Partial: &forgeapi.Partial{Reason: reason}}, nil
		}}, nil, slog.Default())
		_, err := f.tags(t.Context(), "o/r")
		if err == nil || err.Error() != want || errors.Is(err, ErrUpstream) || errors.Is(err, ErrUpstreamRefused) {
			t.Errorf("tags with a %s page = %v, want %q and no upstream mark", reason, err, want)
		}
	}
}

// TestAnonymousForge_OpensOnTheConstantConnection pins what the engine's own
// clients are: the instance's constant bases, anonymous, nothing else set.
func TestAnonymousForge_OpensOnTheConstantConnection(t *testing.T) {
	for family, want := range map[forgeapi.Family]forgeapi.Connection{
		forgeapi.FamilyGitHub: {WebBaseURL: "https://github.com", APIBaseURL: "https://api.github.com", Anonymous: true},
		forgeapi.FamilyGitLab: {WebBaseURL: "https://gitlab.com", Anonymous: true},
	} {
		f := newForge(family, nil, nil, slog.Default())
		if got := fmt.Sprintf("%#v", f.conn); got != fmt.Sprintf("%#v", want) {
			t.Errorf("%s connection = %s, want %s", family, got, fmt.Sprintf("%#v", want))
		}
		first, err := f.reader(t.Context())
		if err != nil {
			t.Fatalf("%s reader = %v", family, err)
		}
		if _, ok := first.(*forgeapi.Client); !ok {
			t.Errorf("%s reader = %T, want the engine's own *forgeapi.Client", family, first)
		}
		if again, _ := f.reader(t.Context()); again != first {
			t.Errorf("%s reader opened a second client, want the first kept", family)
		}
	}
	passed := &fakeForge{t: t}
	if got, _ := newForge(forgeapi.FamilyGitHub, passed, nil, slog.Default()).reader(t.Context()); got != passed {
		t.Errorf("reader = %v, want the app's reader", got)
	}
}

func TestAnonymousForge_AsksTheProxyOnceWhenItOpens(t *testing.T) {
	for family, origin := range map[forgeapi.Family]string{forgeapi.FamilyGitHub: "https://api.github.com:443/", forgeapi.FamilyGitLab: "https://gitlab.com:443/"} {
		var asked []string
		fail := true
		f := newForge(family, nil, func(r *http.Request) (*url.URL, error) {
			asked = append(asked, r.URL.String())
			if fail {
				fail = false
				return nil, errors.New("proxy lookup SECRET-MARK")
			}
			return nil, nil
		}, slog.Default())
		_, err := f.reader(t.Context())
		if err == nil || strings.Contains(err.Error(), "SECRET-MARK") || !strings.Contains(err.Error(), "the outbound proxy setting failed") {
			t.Errorf("%s reader with a failing proxy setting = %v, want the fixed reason", family, err)
		}
		for range 2 {
			if _, err := f.reader(t.Context()); err != nil {
				t.Errorf("%s reader once the setting answers = %v", family, err)
			}
		}
		if len(asked) != 2 || asked[0] != origin || asked[1] != origin {
			t.Errorf("%s proxy asked %v, want %s twice: once for the failed open, once for the open that is kept", family, asked, origin)
		}
	}
}

// tunnelProxy is an HTTP proxy refusing every tunnel, recording each CONNECT
// target and Proxy-Authorization header, and counting connections.
type tunnelProxy struct {
	srv     *httptest.Server
	targets []string
	auth    []string
	conns   atomic.Int32
	mu      sync.Mutex
}

func newTunnelProxy(t *testing.T) *tunnelProxy {
	p := &tunnelProxy{}
	p.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.targets = append(p.targets, r.Method+" "+r.Host)
		p.auth = append(p.auth, r.Header.Get("Proxy-Authorization"))
		p.mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
	}))
	p.srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			p.conns.Add(1)
		}
	}
	p.srv.Start()
	t.Cleanup(p.srv.Close)
	return p
}

func TestAnonymousForge_TheTunnelNamesTheHost(t *testing.T) {
	for family, want := range map[forgeapi.Family]string{forgeapi.FamilyGitHub: "CONNECT api.github.com:443", forgeapi.FamilyGitLab: "CONNECT gitlab.com:443"} {
		p := newTunnelProxy(t)
		proxyURL, _ := url.Parse(p.srv.URL)
		f := newForge(family, nil, func(*http.Request) (*url.URL, error) { return proxyURL, nil }, slog.New(slog.DiscardHandler))
		if _, err := f.latestRelease(t.Context(), "o/r"); err == nil {
			t.Fatalf("%s read through a proxy refusing every tunnel succeeded", family)
		}
		p.mu.Lock()
		if len(p.targets) == 0 || p.targets[0] != want || p.auth[0] != "" {
			t.Errorf("%s proxy saw %v with Proxy-Authorization %q, want %s and none", family, p.targets, p.auth, want)
		}
		p.mu.Unlock()
	}
}

func TestAnonymousForge_AProxyLoginFailsTheReadsUndialled(t *testing.T) {
	p := newTunnelProxy(t)
	proxyURL, _ := url.Parse(p.srv.URL)
	proxyURL.User = url.UserPassword("user", "S3cretPW")
	f := newForge(forgeapi.FamilyGitHub, nil, func(*http.Request) (*url.URL, error) { return proxyURL, nil }, slog.New(slog.DiscardHandler))
	for range 2 {
		_, err := f.latestRelease(t.Context(), "o/r")
		if err == nil || strings.Contains(err.Error(), "S3cretPW") || !strings.Contains(err.Error(), "needs a login") {
			t.Errorf("read through a proxy URL with a login = %v, want the fixed refusal naming no password", err)
		}
		if errors.Is(err, ErrUpstream) || errors.Is(err, ErrUpstreamRefused) {
			t.Errorf("errors.Is(%v, an upstream mark) = true, want a setting refusal", err)
		}
	}
	if n := p.conns.Load(); n != 0 {
		t.Errorf("proxy saw %d connections, want none: the client is refused before it dials", n)
	}
}

func TestAnonymousForge_AProxyURLForgeapiRefusesNamesItsReason(t *testing.T) {
	proxyURL := &url.URL{Scheme: "socks5h", Host: "127.0.0.1:1080"}
	f := newForge(forgeapi.FamilyGitLab, nil, func(*http.Request) (*url.URL, error) { return proxyURL, nil }, slog.New(slog.DiscardHandler))
	_, err := f.latestRelease(t.Context(), "o/r")
	if err == nil || !strings.HasPrefix(err.Error(), "GitLab read: ") || !strings.Contains(err.Error(), "socks5h") {
		t.Errorf("read through a socks5h proxy = %v, want forgeapi's reason for refusing it", err)
	}
	if errors.Is(err, ErrUpstream) || errors.Is(err, ErrUpstreamRefused) {
		t.Errorf("errors.Is(%v, an upstream mark) = true, want a setting refusal", err)
	}
}

// TestAMoveOnALaterPageRestartsTheWalk pins that a list whose second page
// names a move is read again from the new home's first page, the old home's
// rows dropped, with one warning.
func TestAMoveOnALaterPageRestartsTheWalk(t *testing.T) {
	calls := 0
	fake := &fakeForge{t: t, tags: func(repo forgeapi.RepoRef) (forgeapi.Page[forgeapi.Tag], error) {
		calls++
		switch {
		case repo.Selector == "new/r":
			return forgeapi.Page[forgeapi.Tag]{Items: []forgeapi.Tag{{Name: "v2.0.0"}}}, nil
		case calls == 1:
			return forgeapi.Page[forgeapi.Tag]{Items: []forgeapi.Tag{{Name: "v1.0.0"}}, Next: "p2"}, nil
		}
		return forgeapi.Page[forgeapi.Tag]{Items: []forgeapi.Tag{{Name: "v9.9.9"}}, Moved: movedRepo(forgeapi.FamilyGitHub, "new/r")}, nil
	}}
	logger, rec := capture.New()
	tags, err := newForge(forgeapi.FamilyGitHub, fake, nil, logger).tags(t.Context(), "old/r")
	if err != nil || len(tags) != 1 || tags[0].Name != "v2.0.0" {
		t.Errorf("tags = %v, %v; want only the new home's v2.0.0", tags, err)
	}
	if n := movedWarnings(rec); n != 1 || calls != 3 {
		t.Errorf("%d warnings over %d reads, want 1 warning over 3 reads (two pages, then the new home)", n, calls)
	}
}

// TestARateLimitReadsAsTheLimit pins that a read failed under a limit is
// worded by the limit, even when another forgeapi error wraps it.
func TestARateLimitReadsAsTheLimit(t *testing.T) {
	limit := primaryLimit(time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC))
	f := newForge(forgeapi.FamilyGitHub, failingForge(t, &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeAttemptRefused, Refusal: limit}), nil, slog.Default())
	_, err := f.latestRelease(t.Context(), "o/r")
	if want := "GitHub read: " + limit.Error(); err == nil || err.Error() != want {
		t.Errorf("error = %v, want %q", err, want)
	}
	f = newForge(forgeapi.FamilyGitHub, failingForge(t, errors.Join(context.Canceled, limit)), nil, slog.Default())
	if _, err := f.latestRelease(t.Context(), "o/r"); err == nil || err.Error() != "GitHub read: "+limit.Error() {
		t.Errorf("a limit joined with a cancellation reads %v, want the limit", err)
	}
	held := &forgeReadError{msg: limit.Error(), cause: limit, limit: &ForgeRateLimit{Family: "gitlab", ResetAt: 1}}
	f = newForge(forgeapi.FamilyGitHub, failingForge(t, fmt.Errorf("adapter: %w", errors.Join(&forgeapi.Error{Kind: forgeapi.KindNotFound}, held))), nil, slog.Default())
	_, err = f.latestRelease(t.Context(), "o/r")
	if rl, ok := ForgeRateLimitOf(err); !ok || rl != *held.limit || err.Error() != "GitHub read: "+held.Error() {
		t.Errorf("an engine limit behind another refusal reads %v with limit %+v, %v; want the engine's limit and its text", err, rl, ok)
	}
}

func TestAnonymousForge_AnEmptyProxyURLIsRefused(t *testing.T) {
	f := newForge(forgeapi.FamilyGitHub, nil, func(*http.Request) (*url.URL, error) { return &url.URL{}, nil }, slog.Default())
	if _, err := f.reader(t.Context()); err == nil || !strings.Contains(err.Error(), "answered an empty URL") {
		t.Errorf("reader with a proxy answering an empty URL = %v, want the fixed refusal, never a direct client", err)
	}
	if f.anon != nil {
		t.Error("an anonymous client was kept after an empty proxy URL")
	}
}

func TestAnonymousForge_AProxyFailureAfterTheReadEndedIsTheReadsOwn(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(context.Context) (context.Context, context.CancelFunc)
		text string
		is   error
		mark error
	}{
		"cancelled": {end: context.WithCancel, text: "GitHub read canceled", is: context.Canceled},
		"past its deadline": {
			end: func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithDeadline(ctx, time.Unix(1, 0))
			},
			text: "GitHub read timed out", is: context.DeadlineExceeded, mark: ErrUpstream,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := tc.end(t.Context())
			cancel()
			for answer, proxy := range map[string]func(*http.Request) (*url.URL, error){
				"the context's error": func(r *http.Request) (*url.URL, error) { return nil, r.Context().Err() },
				"a URL with a login":  func(*http.Request) (*url.URL, error) { return url.Parse("http://u:p@proxy.test:3128") },
				"an empty URL":        func(*http.Request) (*url.URL, error) { return &url.URL{}, nil },
				"a URL forgeapi.Open refuses": func(*http.Request) (*url.URL, error) {
					return &url.URL{Scheme: "socks5h", Host: "127.0.0.1:1080"}, nil
				},
			} {
				calls := 0
				f := newForge(forgeapi.FamilyGitHub, nil, func(r *http.Request) (*url.URL, error) {
					if calls++; calls > 1 {
						return nil, nil
					}
					return proxy(r)
				}, slog.Default())
				_, err := f.reader(ctx)
				if err == nil || err.Error() != tc.text || !errors.Is(err, tc.is) || (tc.mark != nil) != errors.Is(err, ErrUpstream) {
					t.Errorf("reader with %s = %v, want %q over %v, ErrUpstream %v", answer, err, tc.text, tc.is, tc.mark != nil)
				}
				if _, err := f.reader(t.Context()); err != nil || calls != 2 {
					t.Errorf("a later read = %v after %d proxy calls, want a fresh open that asks again", err, calls)
				}
			}
		})
	}
}

// TestInspect_TheFirstMatchIsErrorsAs pins inspect's first match to what
// errors.As answers for a *forgeapi.Error on the same tree, and which trees
// it refuses.
func TestInspect_TheFirstMatchIsErrorsAs(t *testing.T) {
	var nilFE *forgeapi.Error
	notFound := &forgeapi.Error{Op: "LatestRelease", Status: http.StatusNotFound, Kind: forgeapi.KindNotFound}
	other := &forgeapi.Error{Op: "ListTags", Status: http.StatusGone, Kind: forgeapi.KindNotFound}
	limit := primaryLimit(time.Date(2026, 12, 21, 6, 0, 0, 0, time.UTC))
	for name, tc := range map[string]struct {
		err    error
		broken bool
	}{
		"bare":                    {err: notFound},
		"wrapped":                 {err: fmt.Errorf("adapter: %w", notFound)},
		"joined":                  {err: errors.Join(errors.New("first"), notFound, limit)},
		"a refusal over a limit":  {err: &forgeapi.Error{Code: forgeapi.CodeAttemptRefused, Refusal: limit}},
		"through an As method":    {err: asOnly{limit}},
		"a declined write":        {err: errors.Join(asDeclines{other}, notFound)},
		"valid over a candidate":  {err: errors.Join(asDeclines{other}, asValidOverCandidate{notFound})},
		"nil over a candidate":    {err: errors.Join(asDeclines{other}, asNilOverCandidate{notFound}), broken: true},
		"a bare nil":              {err: nilFE, broken: true},
		"an As answering nil":     {err: asOnly{}, broken: true},
		"a nil after the match":   {err: errors.Join(notFound, nilFE), broken: true},
		"a nil inside a refusal":  {err: &forgeapi.Error{Code: forgeapi.CodeAttemptRefused, Refusal: nilFE}, broken: true},
		"an As nil after a match": {err: errors.Join(notFound, asOnly{})},
		"no forgeapi error":       {err: errors.New("boom")},
	} {
		var want *forgeapi.Error
		matched := errors.As(tc.err, &want)
		got := inspect(tc.err, false)
		if !tc.broken && (got.fe != want || got.matched != matched) {
			t.Errorf("%s: inspect's first match = %v (%v), errors.As = %v (%v)", name, got.fe, got.matched, want, matched)
		}
		if got.broken != tc.broken {
			t.Errorf("%s: inspect broken = %v, want %v", name, got.broken, tc.broken)
		}
	}
}

// TestForgeFailure_AValidFirstMatchIsNotRefused pins that a read is classed
// by the first match errors.As gives, valid, whatever later As methods answer.
func TestForgeFailure_AValidFirstMatchIsNotRefused(t *testing.T) {
	notFound := &forgeapi.Error{Op: "LatestRelease", Status: http.StatusNotFound, Kind: forgeapi.KindNotFound}
	other := &forgeapi.Error{Op: "ListTags", Status: http.StatusGone, Kind: forgeapi.KindNotFound}
	const want = "GitHub read: LatestRelease (status 404)"
	for name, answer := range map[string]error{
		"an As answering nil after the first match":        errors.Join(notFound, asOnly{}),
		"an As answering valid over a candidate it shares": errors.Join(asDeclines{other}, asValidOverCandidate{notFound}),
	} {
		for _, list := range []bool{false, true} {
			f := newForge(forgeapi.FamilyGitHub, failingForge(t, answer), nil, slog.Default())
			var err error
			if list {
				_, err = f.tags(t.Context(), "o/r")
			} else {
				_, err = f.latestRelease(t.Context(), "o/r")
			}
			if err == nil || err.Error() != want {
				t.Errorf("%s, list %v = %v, want %q", name, list, err, want)
			}
		}
	}
}

// TestForgeFailure_AMoveJoinedWithANilIsNotFollowed pins that a move is
// taken only from an error the engine accepts: the read is refused once.
func TestForgeFailure_AMoveJoinedWithANilIsNotFollowed(t *testing.T) {
	var nilFE *forgeapi.Error
	answer := errors.Join(&forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeRepoRefStale, Kind: forgeapi.KindMoved, Moved: movedRepo(forgeapi.FamilyGitHub, "new/r")}, nilFE)
	const want = "GitHub read failed: the reader's error holds a nil *forgeapi.Error"
	for _, list := range []bool{false, true} {
		fake := failingForge(t, answer)
		logger, rec := capture.New()
		f := newForge(forgeapi.FamilyGitHub, fake, nil, logger)
		var err error
		if list {
			_, err = f.tags(t.Context(), "old/r")
		} else {
			_, err = f.latestRelease(t.Context(), "old/r")
		}
		if err == nil || err.Error() != want || errors.Unwrap(err) != nil {
			t.Errorf("list %v = %v, want %q holding no cause", list, err, want)
		}
		if n := fake.reads.Load(); n != 1 || movedWarnings(rec) != 0 {
			t.Errorf("list %v: %d reads and %d move warnings, want 1 and 0", list, n, movedWarnings(rec))
		}
	}
}

// TestAStaleListErrorIsFollowedOnce pins that a list read whose error names
// the move is followed as a single read's is, the old home's rows dropped.
func TestAStaleListErrorIsFollowedOnce(t *testing.T) {
	stale := &forgeapi.Error{Op: "ListTags", Code: forgeapi.CodeRepoRefStale, Kind: forgeapi.KindMoved, Moved: movedRepo(forgeapi.FamilyGitHub, "new/r")}
	for name, pages := range map[string]int{"on the first page": 1, "on a later page": 2} {
		var reads []string
		fake := &fakeForge{t: t, tags: func(repo forgeapi.RepoRef) (forgeapi.Page[forgeapi.Tag], error) {
			reads = append(reads, repo.Selector)
			switch {
			case repo.Selector == "new/r" && reads[len(reads)-2] == "old/r":
				return forgeapi.Page[forgeapi.Tag]{Items: []forgeapi.Tag{{Name: "v2.0.0"}}, Next: "p2"}, nil
			case repo.Selector == "new/r":
				return forgeapi.Page[forgeapi.Tag]{Items: []forgeapi.Tag{{Name: "v3.0.0"}}}, nil
			case len(reads) < pages:
				return forgeapi.Page[forgeapi.Tag]{Items: []forgeapi.Tag{{Name: "v1.0.0"}}, Next: "p2"}, nil
			}
			return forgeapi.Page[forgeapi.Tag]{}, stale
		}}
		logger, rec := capture.New()
		tags, err := newForge(forgeapi.FamilyGitHub, fake, nil, logger).tags(t.Context(), "old/r")
		if err != nil || len(tags) != 2 || tags[0].Name != "v2.0.0" || tags[1].Name != "v3.0.0" {
			t.Errorf("%s: tags = %v, %v; want only the new home's two pages, v2.0.0 and v3.0.0", name, tags, err)
		}
		if want := strings.Repeat("old/r ", pages) + "new/r new/r"; strings.Join(reads, " ") != want || movedWarnings(rec) != 1 {
			t.Errorf("%s: reads %v with %d warnings, want %s with 1", name, reads, movedWarnings(rec), want)
		}
	}
}

// TestForgeFailure_AMoveMetAtTheNewHomeAsTheReadEndsIsTheContexts pins the
// move-only exit after a followed move: the ended context decides.
func TestForgeFailure_AMoveMetAtTheNewHomeAsTheReadEndsIsTheContexts(t *testing.T) {
	for name, tc := range map[string]struct {
		is       error
		text     string
		deadline bool
	}{
		"cancelled":         {text: "GitHub read canceled", is: context.Canceled},
		"past its deadline": {text: "GitHub read timed out", is: context.DeadlineExceeded, deadline: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				for _, list := range []bool{false, true} {
					ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
					end := func() {
						if tc.deadline {
							time.Sleep(2 * time.Minute)
						} else {
							cancel()
						}
					}
					again := laterLimit{armed: new(atomic.Bool), calls: new(atomic.Int32), limit: &forgeapi.Error{Code: forgeapi.CodeRepoRefStale, Moved: movedRepo(forgeapi.FamilyGitHub, "newer/r")}}
					again.armed.Store(true)
					fake := &fakeForge{
						t: t,
						latest: func(repo forgeapi.RepoRef) (forgeapi.Release, error) {
							if repo.Selector == "old/r" {
								return forgeapi.Release{}, &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeRepoRefStale, Kind: forgeapi.KindMoved, Moved: movedRepo(forgeapi.FamilyGitHub, "new/r")}
							}
							end()
							return forgeapi.Release{}, again
						},
						tags: func(repo forgeapi.RepoRef) (forgeapi.Page[forgeapi.Tag], error) {
							if repo.Selector == "old/r" {
								return forgeapi.Page[forgeapi.Tag]{Moved: movedRepo(forgeapi.FamilyGitHub, "new/r")}, nil
							}
							end()
							return forgeapi.Page[forgeapi.Tag]{Moved: movedRepo(forgeapi.FamilyGitHub, "newer/r")}, nil
						},
					}
					logger, rec := capture.New()
					f := newForge(forgeapi.FamilyGitHub, fake, nil, logger)
					var err error
					if list {
						_, err = f.tags(ctx, "old/r")
					} else {
						_, err = f.latestRelease(ctx, "old/r")
					}
					cancel()
					if err == nil || err.Error() != tc.text || !errors.Is(err, tc.is) || errors.Is(err, ErrUpstream) != tc.deadline ||
						errors.Is(err, ErrUpstreamRefused) || errors.Is(err, errRepoMoved) || errors.Is(err, again) {
						t.Errorf("list %v = %v, want %q over %v alone", list, err, tc.text, tc.is)
					}
					if n := fake.reads.Load(); n != 2 || movedWarnings(rec) != 1 || again.calls.Load() != 0 {
						t.Errorf("list %v: %d reads, %d warnings and %d reads of the ended attempt's error, want 2, 1 and 0", list, n, movedWarnings(rec), again.calls.Load())
					}
				}
			})
		})
	}
}

// cancelOnWarn ends a read's context at its first warning, as an app's slow
// synchronous log handler can.
type cancelOnWarn struct{ cancel context.CancelFunc }

func (cancelOnWarn) Enabled(context.Context, slog.Level) bool { return true }
func (h cancelOnWarn) WithAttrs([]slog.Attr) slog.Handler     { return h }
func (h cancelOnWarn) WithGroup(string) slog.Handler          { return h }

func (h cancelOnWarn) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		h.cancel()
	}
	return nil
}

// TestAMoveWarningThatEndsTheReadSendsNoFollowUp pins that a context ended
// while the move warning was logged sends no read to the new home.
func TestAMoveWarningThatEndsTheReadSendsNoFollowUp(t *testing.T) {
	for _, list := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		fake := &fakeForge{
			t: t,
			latest: func(repo forgeapi.RepoRef) (forgeapi.Release, error) {
				if repo.Selector == "old/r" {
					return forgeapi.Release{}, &forgeapi.Error{Op: "LatestRelease", Code: forgeapi.CodeRepoRefStale, Kind: forgeapi.KindMoved, Moved: movedRepo(forgeapi.FamilyGitHub, "new/r")}
				}
				return forgeapi.Release{TagName: "v2.0.0"}, nil
			},
			tags: func(repo forgeapi.RepoRef) (forgeapi.Page[forgeapi.Tag], error) {
				if repo.Selector == "old/r" {
					return forgeapi.Page[forgeapi.Tag]{Moved: movedRepo(forgeapi.FamilyGitHub, "new/r")}, nil
				}
				return forgeapi.Page[forgeapi.Tag]{Items: []forgeapi.Tag{{Name: "v2.0.0"}}}, nil
			},
		}
		f := newForge(forgeapi.FamilyGitHub, fake, nil, slog.New(cancelOnWarn{cancel}))
		var err error
		if list {
			_, err = f.tags(ctx, "old/r")
		} else {
			_, err = f.latestRelease(ctx, "old/r")
		}
		cancel()
		if err == nil || err.Error() != "GitHub read canceled" || fake.reads.Load() != 1 {
			t.Errorf("list %v = %v after %d reads, want %q after 1", list, err, fake.reads.Load(), "GitHub read canceled")
		}
	}
}

// laterLimit is an adapter error whose As exposes a rate limit only once
// armed, and which counts its As and Unwrap calls.
type laterLimit struct {
	armed *atomic.Bool
	calls *atomic.Int32
	limit *forgeapi.Error
}

func (laterLimit) Error() string { return "adapter" }

func (e laterLimit) Unwrap() error {
	e.calls.Add(1)
	return nil
}

func (e laterLimit) As(target any) bool {
	e.calls.Add(1)
	p, ok := target.(**forgeapi.Error)
	if ok && e.armed.Load() {
		*p = e.limit
		return true
	}
	return false
}

// TestForgeRateLimitOf_ReadsTheEnginesVerdict pins that the rate limit of an
// error the engine returned is the engine's reading when the read failed:
// nothing under it is read again.
func TestForgeRateLimitOf_ReadsTheEnginesVerdict(t *testing.T) {
	adapter := laterLimit{armed: new(atomic.Bool), calls: new(atomic.Int32), limit: primaryLimit(time.Date(2026, 12, 21, 6, 0, 0, 0, time.UTC))}
	f := newForge(forgeapi.FamilyGitHub, failingForge(t, adapter), nil, slog.Default())
	_, err := f.latestRelease(t.Context(), "o/r")
	if err == nil || err.Error() != "GitHub read failed" {
		t.Fatalf("latestRelease = %v, want %q", err, "GitHub read failed")
	}
	read := adapter.calls.Load()
	if read != 2 {
		t.Errorf("the read called the reader's error's As and Unwrap %d times, want one each", read)
	}
	adapter.armed.Store(true)
	for range 2 {
		if rl, ok := ForgeRateLimitOf(err); ok {
			t.Errorf("ForgeRateLimitOf(the engine's error) = %+v, want none: the engine read none", rl)
		}
	}
	if n := adapter.calls.Load(); n != read {
		t.Errorf("ForgeRateLimitOf called the reader's error %d times, want 0", n-read)
	}
}

// deadlineByIs is an adapter error that is a deadline only through its Is
// method, as errors.Is reads one.
type deadlineByIs struct{}

func (deadlineByIs) Error() string        { return "adapter deadline" }
func (deadlineByIs) Is(target error) bool { return target == context.DeadlineExceeded }

// hooked is an adapter error whose As answers fe, when set or nilMatch, and
// whose Is claims a deadline; it counts each call.
type hooked struct {
	as, is   *atomic.Int32
	fe       *forgeapi.Error
	nilMatch bool
}

func (hooked) Error() string { return "adapter" }

func (e hooked) As(target any) bool {
	e.as.Add(1)
	p, ok := target.(**forgeapi.Error)
	if ok && (e.fe != nil || e.nilMatch) {
		*p = e.fe
		return true
	}
	return false
}

func (e hooked) Is(target error) bool {
	e.is.Add(1)
	return target == context.DeadlineExceeded
}

// TestInspect_RunsNoHookItDoesNotNeed pins that inspect asks for a deadline
// only once it matched no forge error, and that ForgeRateLimitOf stops at the
// first limit.
func TestInspect_RunsNoHookItDoesNotNeed(t *testing.T) {
	notFound := &forgeapi.Error{Op: "LatestRelease", Status: http.StatusNotFound, Kind: forgeapi.KindNotFound}
	withFE := hooked{as: new(atomic.Int32), is: new(atomic.Int32), fe: notFound}
	if got := inspect(withFE, false); got.fe != notFound || got.deadline || withFE.is.Load() != 0 {
		t.Errorf("inspect of a forge error = %+v after %d Is calls, want the forge error and no Is call", got, withFE.is.Load())
	}
	without := hooked{as: new(atomic.Int32), is: new(atomic.Int32)}
	if got := inspect(without, false); got.fe != nil || !got.deadline || without.is.Load() != 1 {
		t.Errorf("inspect of a deadline = %+v after %d Is calls, want a deadline from one", got, without.is.Load())
	}
	nilFirst := hooked{as: new(atomic.Int32), is: new(atomic.Int32), nilMatch: true}
	if got := inspect(nilFirst, false); !got.broken || got.deadline || nilFirst.is.Load() != 0 {
		t.Errorf("inspect of a nil first match = %+v after %d Is calls, want broken and no Is call", got, nilFirst.is.Load())
	}
	later := hooked{as: new(atomic.Int32), is: new(atomic.Int32)}
	if _, ok := ForgeRateLimitOf(errors.Join(primaryLimit(time.Now()), later)); !ok || later.as.Load() != 0 || later.is.Load() != 0 {
		t.Errorf("ForgeRateLimitOf ran %d As and %d Is calls past the first limit, want none", later.as.Load(), later.is.Load())
	}
}

// TestAnonymousForge_AsksTheProxyWithNoLockHeld: Config.Proxy is the app's
// code, so the engine asks it holding none of its locks.
func TestAnonymousForge_AsksTheProxyWithNoLockHeld(t *testing.T) {
	var f *forge
	asked, free := false, false
	f = newForge(forgeapi.FamilyGitHub, nil, func(*http.Request) (*url.URL, error) {
		asked = true
		if f.mu.TryLock() {
			free = true
			f.mu.Unlock()
		}
		return nil, nil
	}, slog.New(slog.DiscardHandler))
	if _, err := f.reader(t.Context()); err != nil {
		t.Fatalf("reader = %v", err)
	}
	if !asked || !free {
		t.Errorf("proxy asked %v with the forge lock free %v, want asked with it free", asked, free)
	}
}

// TestAnonymousForge_TwoFirstReadsKeepOneClient: two first reads ask the
// proxy at once, neither waiting on the other, and both get the client kept.
func TestAnonymousForge_TwoFirstReadsKeepOneClient(t *testing.T) {
	var arrived atomic.Int32
	both := make(chan struct{})
	f := newForge(forgeapi.FamilyGitHub, nil, func(*http.Request) (*url.URL, error) {
		if arrived.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
			return nil, nil
		case <-time.After(10 * time.Second):
			return nil, errors.New("the other first read did not ask the proxy within 10s")
		}
	}, slog.New(slog.DiscardHandler))
	type answer struct {
		r   ForgeReader
		err error
	}
	answers := make(chan answer, 2)
	for range 2 {
		go func() {
			r, err := f.reader(t.Context())
			answers <- answer{r, err}
		}()
	}
	a, b := within(t, "a first read", answers), within(t, "the other first read", answers)
	if a.err != nil || b.err != nil || a.r == nil {
		t.Fatalf("first reads = %v and %v, want both to open", a.err, b.err)
	}
	if a.r != b.r {
		t.Error("two first reads got two clients, want both the one kept")
	}
	if again, err := f.reader(t.Context()); err != nil || again != a.r {
		t.Errorf("a later read = %v, want the client kept", err)
	}
}
