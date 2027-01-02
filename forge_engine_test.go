package toolbelt

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/forgeapi/v3/github/githubtest"
	"github.com/cplieger/forgeapi/v3/gitlab/gitlabtest"
	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/scheduler/v3/admit"
)

// engineReading is an engine built through New whose GitHub reads go to gh.
func engineReading(t *testing.T, gh ForgeReader, seed *Manifest) *Engine {
	t.Helper()
	dir := t.TempDir()
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), GitHub: gh, Seed: seed, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	return e
}

// releaseSeed is a manifest holding the named release tools, enabled at
// v1.0.0 and not installed.
func releaseSeed(names ...string) *Manifest {
	seed := &Manifest{Tools: map[string]Tool{}}
	for _, n := range names {
		seed.Tools[n] = Tool{Source: "release:github/o/" + n, Version: "v1.0.0"}
	}
	return seed
}

// assertRateLimitedJob checks a failed job carries the anonymous GitHub limit
// resetting at reset, to a Go consumer (Err) and on the wire.
func assertRateLimitedJob(t *testing.T, what string, jv *Job, reset time.Time) {
	t.Helper()
	if jv.State != JobFailed {
		t.Fatalf("%s job state = %q (error %q), want %q", what, jv.State, jv.Error, JobFailed)
	}
	want := ForgeRateLimit{Family: "github", ResetAt: UnixMillis(reset.UnixMilli())}
	if rl, ok := ForgeRateLimitOf(jv.Err()); !ok || rl != want {
		t.Errorf("%s: ForgeRateLimitOf(Job.Err() = %v) = %+v, %v; want %+v", what, jv.Err(), rl, ok, want)
	}
	raw, err := json.Marshal(jv)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		RateLimit *ForgeRateLimit `json:"rate_limit"`
		ErrorCode string          `json:"error_code"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.ErrorCode != ErrorCodeForgeRateLimited || wire.RateLimit == nil || *wire.RateLimit != want {
		t.Errorf("%s job JSON = %s, want error_code %q and rate_limit %+v", what, raw, ErrorCodeForgeRateLimited, want)
	}
}

func TestInstallJob_RateLimitReachesTheFailedJob(t *testing.T) {
	reset := time.Date(2026, 10, 5, 9, 30, 0, 0, time.UTC)
	e := engineReading(t, failingForge(t, primaryLimit(reset)), nil)

	jv, err := e.Add(t.Context(), &AddRequest{Name: "r", Source: "release:github/o/r", Version: "v1.0.0"})
	if err != nil {
		t.Fatalf("Add(r, release:github/o/r@v1.0.0) = %v", err)
	}
	final, err := e.Wait(t.Context(), jv.ID)
	if err != nil {
		t.Fatalf("Wait(%s) = %v", jv.ID, err)
	}
	assertRateLimitedJob(t, "install", final, reset)
}

func TestAdd_RateLimitReachesTheCaller(t *testing.T) {
	e := engineReading(t, failingForge(t, primaryLimit(time.Now().Add(time.Hour))), nil)
	_, err := e.Add(t.Context(), &AddRequest{Name: "r", Source: "release:github/o/r"})
	if _, ok := ForgeRateLimitOf(err); !ok {
		t.Errorf("Add(r, release:github/o/r) = %v, want a forge rate limit", err)
	}
}

func TestEnsureInstalled_RateLimitReachesTheCaller(t *testing.T) {
	e := engineReading(t, failingForge(t, primaryLimit(time.Now().Add(time.Hour))), releaseSeed("r"))
	if _, ok := ForgeRateLimitOf(e.EnsureInstalled(t.Context(), "r")); !ok {
		t.Errorf("EnsureInstalled(r) = %v, want a forge rate limit", e.EnsureInstalled(t.Context(), "r"))
	}
}

func TestReconcileJob_RateLimitSurvivesSeveralFailures(t *testing.T) {
	reset := time.Date(2026, 10, 5, 9, 30, 0, 0, time.UTC)
	e := engineReading(t, failingForge(t, primaryLimit(reset)), releaseSeed("a", "b"))
	jv, _, err := e.Reconcile(ReconcileMissing)
	if err != nil || jv == nil {
		t.Fatalf("Reconcile(missing) = %v, %v; want a job", jv, err)
	}
	final, err := e.Wait(t.Context(), jv.ID)
	if err != nil {
		t.Fatalf("Wait(%s) = %v", jv.ID, err)
	}
	assertRateLimitedJob(t, "reconcile of two tools", final, reset)
}

func TestUpdateJob_RateLimitedVersionCheckFailsTheJob(t *testing.T) {
	reset := time.Date(2026, 10, 5, 9, 30, 0, 0, time.UTC)
	e := engineReading(t, failingForge(t, primaryLimit(reset)), releaseSeed("r"))
	jv, err := e.Update("r")
	if err != nil {
		t.Fatalf("Update(r) = %v", err)
	}
	final, err := e.Wait(t.Context(), jv.ID)
	if err != nil {
		t.Fatalf("Wait(%s) = %v", jv.ID, err)
	}
	assertRateLimitedJob(t, "update", final, reset)
}

// TestUpdateJob_ARateLimitedAssetListingFailsTheJob pins that a release:
// tool's asset listing the forge refused keeps the rate limit.
func TestUpdateJob_ARateLimitedAssetListingFailsTheJob(t *testing.T) {
	reset := time.Date(2026, 10, 5, 9, 30, 0, 0, time.UTC)
	gh := &fakeForge{
		t:      t,
		latest: func(forgeapi.RepoRef) (forgeapi.Release, error) { return forgeapi.Release{TagName: "v2.0.0"}, nil },
		byTag: func(forgeapi.RepoRef, string) (forgeapi.Release, error) {
			return forgeapi.Release{}, primaryLimit(reset)
		},
	}
	e := engineReading(t, gh, releaseSeed("r"))
	jv, err := e.Update("r")
	if err != nil {
		t.Fatalf("Update(r) = %v", err)
	}
	final, err := e.Wait(t.Context(), jv.ID)
	if err != nil {
		t.Fatalf("Wait = %v", err)
	}
	assertRateLimitedJob(t, "update", final, reset)
}

// TestUpdateJob_AWriteFailureKeepsTheFailedChecks pins that a manifest write
// that ends an update keeps the earlier failed checks, the rate limit included.
func TestUpdateJob_AWriteFailureKeepsTheFailedChecks(t *testing.T) {
	reset := time.Date(2026, 10, 5, 9, 30, 0, 0, time.UTC)
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"version":"2.0.0"}`))
	}))
	e := newTestEngineClient(t, nil, srv.Client(), &Manifest{Tools: map[string]Tool{
		"a": {Source: "release:github/o/a", Version: "v1.0.0"},
		"b": {Source: "npm:b", Version: "1.0.0"},
	}})
	e.versions.forges.github = newForge(forgeapi.FamilyGitHub, failingForge(t, primaryLimit(reset)), nil, slog.Default())
	swapBarriers(t, nil, nil, func(ctx context.Context, path string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
		if filepath.Base(path) == "tools.json" {
			return filesafe.Result{}, enospc(path)
		}
		return filesafe.WriteFile(ctx, path, data, opts...)
	})
	jv, err := e.Update()
	if err != nil {
		t.Fatalf("Update() = %v", err)
	}
	final, err := e.Wait(t.Context(), jv.ID)
	if err != nil {
		t.Fatalf("Wait = %v", err)
	}
	assertRateLimitedJob(t, "update", final, reset)
	if !strings.Contains(final.Error, "a: version check") || !errors.Is(final.Err(), syscall.ENOSPC) {
		t.Errorf("update job error %q, want a's failed check and the write's ENOSPC", final.Error)
	}
}

// githubFake is forgeapi's fake github.com serving release r of o/r with its
// assets, and tags count tags of o/r, v1.0.<i>.
func githubFake(t *testing.T, tags int) *githubtest.Fake {
	t.Helper()
	fake := githubtest.New(t, forgeapi.ProductGitHubCom)
	fake.AddRepo(&githubtest.Repo{Owner: forgeapi.Owner{Login: "o"}, Name: "r", ID: 42, DefaultBranch: "main"})
	fake.Releases.Add("o/r", &githubtest.Release{
		ID: 1, TagName: "v2.0.0", Target: "main", Latest: true,
		Assets: []githubtest.Asset{{ID: 2, Name: "r-linux-amd64.tar.gz"}, {ID: 3, Name: "checksums.txt"}},
	})
	for i := range tags {
		fake.Releases.AddTag("o/r", githubtest.Tag{Name: "v1.0." + strconv.Itoa(i), Commit: fmt.Sprintf("%040x", i+1)})
	}
	return fake
}

// An organization can refuse the app's sign-in and still show its public repositories to
// everybody, as GitHub does for a key that has no single sign-on or comes from an address
// outside its list.
func TestForge_ARefusedSignInIsReadWithoutOne(t *testing.T) {
	const route, sum = "GET /repos/o/r/releases/latest", "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	refuse := func(f *githubtest.Fake, route string, status int) {
		f.Answer(route, status, nil, `{"message":"Although you appear to have the correct authorization credentials, the o organization has an IP allow list enabled"}`)
	}
	for name, tc := range map[string]struct {
		key     string
		status  int
		private bool
		want    string
		asked   int
	}{
		"a public repository":          {key: "made-up", status: http.StatusForbidden, want: "v2.0.0", asked: 1},
		"a private one, or no release": {key: "made-up", status: http.StatusForbidden, private: true, asked: 1},
		"GitHub itself is at fault":    {key: "made-up", status: http.StatusInternalServerError},
		"there was no sign-in to it":   {status: http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			signedIn, public := githubFake(t, 0), githubFake(t, 0)
			refuse(signedIn, route, tc.status)
			if tc.private {
				refuse(public, route, http.StatusNotFound)
			}
			f := newForge(forgeapi.FamilyGitHub, signedIn.Client(t, tc.key), nil, slog.New(slog.DiscardHandler))
			f.anon = public.Client(t, "")
			rel, err := f.latestRelease(t.Context(), "o/r")
			if rel.TagName != tc.want || (err == nil) != (tc.want != "") || public.Sent(route) != tc.asked {
				t.Errorf("latest release = %q, %v after %d reads without the sign-in, want %q after %d", rel.TagName, err, public.Sent(route), tc.want, tc.asked)
			}
			if failed, ok := errors.AsType[*forgeReadError](err); ok && (!strings.Contains(err.Error(), strconv.Itoa(tc.status)) || failed.missing != tc.private) {
				t.Errorf("error = %v, missing %v; want the first answer, %d, and missing %v, so that the tags are asked next", err, failed.missing, tc.status, tc.private)
			}
		})
	}
	t.Run("who built a file", func(t *testing.T) {
		signedIn, public := githubFake(t, 0), githubFake(t, 0)
		ask := "GET /repos/o/r/attestations/" + sum
		refuse(signedIn, ask, http.StatusForbidden)
		public.Attestations.Add("o/r", sum, "provenance", []byte(`{}`))
		f := newForge(forgeapi.FamilyGitHub, &signedReader{ForgeReader: &fakeForge{t: t}, c: signedIn.Client(t, "made-up")}, nil, slog.New(slog.DiscardHandler))
		f.anon = public.Client(t, "")
		held, err := f.attestations(t.Context(), "o/r", [32]byte{})
		if err != nil || len(held) != 1 || signedIn.Sent(ask) != 1 || public.Sent(ask) != 1 {
			t.Errorf("attestations = %d, %v after %d and %d requests, want the one GitHub shows to everybody after one each", len(held), err, signedIn.Sent(ask), public.Sent(ask))
		}
	})
	t.Run("a list refused at its second page", func(t *testing.T) {
		page := 0
		signedIn := &fakeForge{t: t, releases: func(forgeapi.RepoRef) (forgeapi.Page[forgeapi.Release], error) {
			if page++; page > 1 {
				return forgeapi.Page[forgeapi.Release]{}, &forgeapi.Error{Op: "ListReleases", Family: forgeapi.FamilyGitHub, Status: http.StatusForbidden, Kind: forgeapi.KindForbidden}
			}
			return forgeapi.Page[forgeapi.Release]{Items: []forgeapi.Release{{TagName: "v3.0.0-rc.1"}}, Next: "2"}, nil
		}}
		f := newForge(forgeapi.FamilyGitHub, signedIn, nil, slog.New(slog.DiscardHandler))
		f.anon = githubFake(t, 0).Client(t, "")
		var seen []string
		err := f.newestReleases(t.Context(), "o/r", 3, func(rels []forgeapi.Release) bool {
			for i := range rels {
				seen = append(seen, rels[i].TagName)
			}
			return false
		})
		if err == nil || !slices.Equal(seen, []string{"v3.0.0-rc.1"}) {
			t.Errorf("newest releases = %v, %v, want the first page once and the refusal", seen, err)
		}
	})
	t.Run("the caller gives up meanwhile", func(t *testing.T) {
		signedIn := githubFake(t, 0)
		refuse(signedIn, route, http.StatusForbidden)
		ctx, cancel := context.WithCancel(t.Context())
		giveUp := func(*http.Request) (*url.URL, error) {
			cancel()
			return nil, errors.New("no proxy")
		}
		f := newForge(forgeapi.FamilyGitHub, signedIn.Client(t, "made-up"), giveUp, slog.New(slog.DiscardHandler))
		if _, err := f.latestRelease(ctx, "o/r"); !errors.Is(err, context.Canceled) {
			t.Errorf("latest release = %v, want that the read was canceled", err)
		}
	})
}

// pastTheBudget is a list of five pages of 100, longer than forgeapi's
// default budget of three, so a walk of it reads on past the page that budget
// marks.
const pastTheBudget = 450

// assertFivePages fails t unless queries ask for pages 1 to 5 in order, 100
// rows each.
func assertFivePages(t *testing.T, what string, queries []string) {
	t.Helper()
	if len(queries) != 5 {
		t.Fatalf("%s read with queries %q, want 5 pages", what, queries)
	}
	for i, q := range queries {
		v, err := url.ParseQuery(q)
		if page := v.Get("page"); err != nil || v.Get("per_page") != "100" || (page != strconv.Itoa(i+1) && (i > 0 || page != "")) {
			t.Errorf("%s page %d read with query %q, want per_page=100 and page=%d", what, i+1, q, i+1)
		}
	}
}

// TestAPassedForgeapiClientServesTheReads drives the forge reads through a
// real *forgeapi.Client on forgeapi's fake github.com: the latest release,
// the asset listing and a tag walk past the client's page budget.
func TestAPassedForgeapiClientServesTheReads(t *testing.T) {
	fake := githubFake(t, pastTheBudget)
	e := engineReading(t, fake.Client(t, "tok"), nil)

	if got, err := e.versions.Latest(t.Context(), &Tool{Source: "release:github/o/r"}, nil); err != nil || got != "v2.0.0" {
		t.Errorf("Latest(release:github/o/r) = %q, %v; want v2.0.0", got, err)
	}
	assets, home, err := e.inst.listReleaseAssets(t.Context(), releaseRef{Host: releaseHostGitHub, Path: "o/r"}, "v2.0.0")
	if err != nil || strings.Join(assets, " ") != "r-linux-amd64.tar.gz checksums.txt" || home.Path != "o/r" {
		t.Errorf("listReleaseAssets(o/r v2.0.0) = %v, %+v, %v; want both assets at o/r", assets, home, err)
	}
	got, err := e.versions.Latest(t.Context(), &Tool{Source: "aqua:o/r"}, &AquaPackage{VersionSource: "github_tag", VersionPrefix: "v"})
	if want := "v1.0." + strconv.Itoa(pastTheBudget-1); err != nil || got != want {
		t.Errorf("Latest(aqua:o/r, github_tag) = %q, %v; want %s from the last page", got, err, want)
	}
	var pages []string
	for _, r := range fake.Requests() {
		if r.Route == "GET /repos/o/r/tags" {
			pages = append(pages, r.Query)
		}
	}
	assertFivePages(t, "tag list", pages)
}

// TestAReaderAdmittingNoListPageFailsTheWalk pins a passed client whose page
// budget admits no page: forgeapi sends nothing and marks each page, and the
// walk fails with the budget named rather than reading forever.
func TestAReaderAdmittingNoListPageFailsTheWalk(t *testing.T) {
	fake := githubFake(t, 5)
	e := engineReading(t, fake.Client(t, "tok", forgeapi.WithListPages(0)), nil)
	_, err := e.versions.Latest(t.Context(), &Tool{Source: "aqua:o/r"}, &AquaPackage{VersionSource: "github_tag"})
	if err == nil || !strings.HasSuffix(err.Error(), "GitHub read: the reader's list page budget lets no further page of the version list be read: allow it at least one list page") || errors.Is(err, ErrUpstream) {
		t.Errorf("Latest with a reader admitting no list page = %v, want the page budget named and no upstream mark", err)
	}
	if n := fake.Sent("GET /repos/o/r/tags"); n != 0 {
		t.Errorf("tag pages sent = %d, want none", n)
	}
}

// TestAForgeAnswerIsClassedAsForgeapiClassesIt drives each failure class
// through a real client, so the classes are forgeapi's own: a 2xx it cannot
// decode and a 5xx a retry may clear are ErrUpstream, a 5xx none clears is
// ErrUpstreamRefused, a 404 neither, and a 429 is a rate limit.
func TestAForgeAnswerIsClassedAsForgeapiClassesIt(t *testing.T) {
	for name, tc := range map[string]struct {
		mark    error
		body    string
		status  int
		limited bool
	}{
		"a 2xx that does not decode": {status: http.StatusOK, body: `<html>not an answer</html>`, mark: ErrUpstream},
		"a 503":                      {status: http.StatusServiceUnavailable, body: `{"message":"busy"}`, mark: ErrUpstream},
		"a 501":                      {status: http.StatusNotImplemented, body: `{"message":"no"}`, mark: ErrUpstreamRefused},
		"a 404":                      {status: http.StatusNotFound, body: `{"message":"Not Found"}`},
		"a 429":                      {status: http.StatusTooManyRequests, body: `{"message":"slow down"}`, limited: true},
	} {
		t.Run(name, func(t *testing.T) {
			fake := githubFake(t, 0)
			fake.Answer("GET /repos/o/r/releases/latest", tc.status, nil, tc.body)
			e := engineReading(t, fake.Client(t, "tok"), nil)
			_, err := e.Add(t.Context(), &AddRequest{Name: "r", Source: "release:github/o/r"})
			for _, m := range []error{ErrUpstream, ErrUpstreamRefused} {
				if errors.Is(err, m) != (m == tc.mark) {
					t.Errorf("Add = %v: errors.Is(%v) = %v, want %v", err, m, m != tc.mark, m == tc.mark)
				}
			}
			if _, limited := ForgeRateLimitOf(err); err == nil || limited != tc.limited {
				t.Errorf("Add = %v: rate limited %v, want %v", err, limited, tc.limited)
			}
		})
	}
}

// TestAForgeHoldSendsNothing pins the limit end to end on a real client: the
// refused read carries the limit, and a read inside forgeapi's hold reads as
// the same limit with nothing sent.
func TestAForgeHoldSendsNothing(t *testing.T) {
	reset := time.Now().Add(time.Hour).Truncate(time.Second).UTC()
	fake := githubFake(t, 0)
	fake.Answer("GET /repos/o/r/releases/latest", http.StatusForbidden, http.Header{
		"X-RateLimit-Limit": {"5000"}, "X-RateLimit-Remaining": {"0"}, "X-RateLimit-Used": {"5000"},
		"X-RateLimit-Reset": {strconv.FormatInt(reset.Unix(), 10)}, "X-RateLimit-Resource": {"core"},
	}, `{"message":"API rate limit exceeded for user ID 1."}`)
	e := engineReading(t, fake.Client(t, "tok"), nil)
	want := ForgeRateLimit{Family: "github", ResetAt: UnixMillis(reset.UnixMilli()), Authenticated: true}
	for i := range 2 {
		_, err := e.versions.Latest(t.Context(), &Tool{Source: "release:github/o/r"}, nil)
		if rl, ok := ForgeRateLimitOf(err); !ok || rl != want {
			t.Errorf("read %d = %v: limit %+v, %v; want %+v", i+1, err, rl, ok, want)
		}
	}
	if n := fake.Sent("GET /repos/o/r/releases/latest"); n != 1 {
		t.Errorf("latest-release requests sent = %d, want 1: the read inside the hold is held unsent", n)
	}
}

// TestAPassedGitLabClientServesTheReads drives the GitLab reads of a project
// in a subgroup through a real *forgeapi.Client on forgeapi's fake gitlab.com:
// the release walk across pages, picked by version, and a release's links as
// its assets.
func TestAPassedGitLabClientServesTheReads(t *testing.T) {
	fake := gitlabtest.New(t)
	fake.Add(gitlabtest.Namespace{ID: 5, Path: "o", Name: "o", Kind: forgeapi.OwnerOrg})
	fake.Add(gitlabtest.Namespace{ID: 6, Path: "o/sub", Name: "sub", Kind: forgeapi.OwnerOrg})
	fake.AddProject(&gitlabtest.Project{ID: 42, Path: "o/sub/r", Name: "r", DefaultBranch: "main", Visibility: "public"})
	// Released newest first, so the highest version, released first, sits on
	// the last page, past the client's page budget.
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range pastTheBudget {
		at := day.Add(-time.Duration(i) * time.Hour)
		rel := &gitlabtest.Release{TagName: "v1.0." + strconv.Itoa(i), Commit: fmt.Sprintf("%040x", i+1), CreatedAt: at, ReleasedAt: at}
		if i == 7 {
			at = day.Add(1000 * time.Hour) // released last, a back-branch patch
			rel.ReleasedAt = at
			rel.Links = []gitlabtest.Link{{ID: 51, Name: "r-linux-amd64.tar.gz", URL: "https://gitlab.com/o/sub/r/-/releases/v1.0.7/downloads/r-linux-amd64.tar.gz", LinkType: "package"}}
		}
		fake.Releases.Add(42, rel)
	}
	dir := t.TempDir()
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), GitLab: fake.Client(t, "glpat-tok"), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })

	want := "v1.0." + strconv.Itoa(pastTheBudget-1)
	if got, err := e.versions.Latest(t.Context(), &Tool{Source: "release:gitlab/o/sub/r"}, nil); err != nil || got != want {
		t.Errorf("Latest(release:gitlab/o/sub/r) = %q, %v; want %s, the highest version across every page", got, err, want)
	}
	var pages []string
	for _, r := range fake.Requests() {
		if r.Route == "GET /projects/o%2Fsub%2Fr/releases" {
			pages = append(pages, r.Query)
		}
	}
	assertFivePages(t, "release list", pages)
	assets, home, err := e.inst.listReleaseAssets(t.Context(), releaseRef{Host: releaseHostGitLab, Path: "o/sub/r"}, "v1.0.7")
	if err != nil || strings.Join(assets, " ") != "r-linux-amd64.tar.gz" || home.Path != "o/sub/r" {
		t.Errorf("listReleaseAssets(o/sub/r v1.0.7) = %v, %+v, %v; want the release's link at o/sub/r", assets, home, err)
	}
}

// TestUpdateJob_ALaterRateLimitSurvivesAnEarlierFailure pins that a bulk
// update's failed checks keep the rate limit one of them hit, when an earlier
// tool's check failed with no limit.
func TestUpdateJob_ALaterRateLimitSurvivesAnEarlierFailure(t *testing.T) {
	reset := time.Date(2026, 10, 5, 9, 30, 0, 0, time.UTC)
	gh := &fakeForge{t: t, latest: func(repo forgeapi.RepoRef) (forgeapi.Release, error) {
		if repo.Selector == "o/a" {
			return forgeapi.Release{}, &forgeapi.Error{Op: "LatestRelease", Family: forgeapi.FamilyGitHub, Status: http.StatusNotFound, Kind: forgeapi.KindNotFound}
		}
		return forgeapi.Release{}, primaryLimit(reset)
	}, releases: func(forgeapi.RepoRef) (forgeapi.Page[forgeapi.Release], error) {
		return forgeapi.Page[forgeapi.Release]{}, nil
	}}
	e := engineReading(t, gh, releaseSeed("a", "b"))
	jv, err := e.Update("a", "b")
	if err != nil {
		t.Fatalf("Update(a, b) = %v", err)
	}
	final, err := e.Wait(t.Context(), jv.ID)
	if err != nil {
		t.Fatalf("Wait(%s) = %v", jv.ID, err)
	}
	assertRateLimitedJob(t, "update of a failing and a rate-limited tool", final, reset)
}

// TestUpdateJob_AReaderSentinelDoesNotClassTheJob pins that a failed job's
// error code and timeout are the engine's class: toolbelt and scheduler
// sentinels inside a reader's own error change neither the view nor the log.
func TestUpdateJob_AReaderSentinelDoesNotClassTheJob(t *testing.T) {
	gh := failingForge(t, &forgeapi.Error{
		Op: "LatestRelease", Family: forgeapi.FamilyGitHub, Status: http.StatusNotFound, Kind: forgeapi.KindNotFound,
		Refusal: errors.Join(ErrDpkgInterrupted, ErrAptUnavailable, admit.ErrTimeout),
	})
	dir := t.TempDir()
	logger, rec := capture.New()
	ended := make(chan *Job, 1)
	e, err := New(&Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), GitHub: gh, Seed: releaseSeed("r"), Logger: logger,
		// A job's log line is written before the delivery of its change.
		OnJobChanged: func(j *Job) {
			if j.State == JobFailed || j.State == JobDone || j.State == JobCancelled {
				select {
				case ended <- j:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	if _, err := e.Update("r"); err != nil {
		t.Fatalf("Update(r) = %v", err)
	}
	final := endedJob(t, ended)
	if final.State != JobFailed || final.ErrorCode != "" || strings.HasPrefix(final.Error, "timed out") {
		t.Errorf("job = %s, error_code %q, error %q; want failed with no error code, not timed out", final.State, final.ErrorCode, final.Error)
	}
	if strings.Contains(logged(rec), "tools.job.timed_out") || !strings.Contains(logged(rec), "tools.job.failed") {
		t.Errorf("job log = %s, want a failure, not a timeout", logged(rec))
	}
}

func TestUpdateJob_AReaderErrorIsReadOnce(t *testing.T) {
	adapter := laterLimit{armed: new(atomic.Bool), calls: new(atomic.Int32), limit: primaryLimit(time.Now().Add(time.Hour))}
	gh := failingForge(t, adapter)
	dir := t.TempDir()
	ended := make(chan *Job, 1)
	e, err := New(&Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), GitHub: gh, Seed: releaseSeed("r"), Logger: slog.New(slog.DiscardHandler),
		OnJobChanged: func(j *Job) {
			if j.State == JobFailed || j.State == JobDone || j.State == JobCancelled {
				select {
				case ended <- j:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := e.Update("r"); err != nil {
		t.Fatalf("Update(r) = %v", err)
	}
	final := endedJob(t, ended)
	shutdownForTest(t, e)
	adapter.armed.Store(true)
	_, _, recent := e.Jobs()
	if _, limited := ForgeRateLimitOf(final.Err()); final.State != JobFailed || limited || final.ErrorCode != "" || len(recent) == 0 || recent[0].ErrorCode != "" {
		t.Errorf("a read the engine found no limit in reads as limited later: %+v", final)
	}
	if n, reads := adapter.calls.Load(), gh.reads.Load(); reads == 0 || n != 2*reads {
		t.Errorf("the reader's error's As and Unwrap ran %d times over %d reads, want once each per read", n, reads)
	}
}

// endedJob is the first ended job ended delivers, within a bound.
func endedJob(t *testing.T, ended <-chan *Job) *Job {
	t.Helper()
	select {
	case j := <-ended:
		return j
	case <-time.After(30 * time.Second):
		t.Fatal("no job ended within 30 s")
		return nil
	}
}

// TestAMovedReleaseDownloadsFromItsNewHome pins that a release read at the
// new home a move names downloads its asset and its checksum file from that
// home, a GitLab group path included, and never from the old one.
func TestAMovedReleaseDownloadsFromItsNewHome(t *testing.T) {
	asset := "r_linux_" + runtime.GOARCH + ".tar.gz"
	archive := tarGz(t, map[string]string{"r": "#!/bin/sh\necho ok\n"})
	sum := fmt.Sprintf("%x", sha256.Sum256(archive))
	cases := []struct {
		name, ref, old, home, files string
		family                      forgeapi.Family
	}{
		{"github", "github/old/r", "old/r", "new/r", "github.com/new/r/releases/download/v1.0.0/", forgeapi.FamilyGitHub},
		{"gitlab group path", "gitlab/g/old", "g/old", "g/sub/r", "gitlab.com/g/sub/r/-/releases/v1.0.0/downloads/", forgeapi.FamilyGitLab},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var asked []string
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked = append(asked, r.Host+r.URL.Path)
				switch r.Host + r.URL.Path {
				case tc.files + asset:
					_, _ = w.Write(archive)
				case tc.files + "checksums.txt":
					fmt.Fprintf(w, "%s  %s\n", sum, asset)
				default:
					http.NotFound(w, r)
				}
			}))
			reader := &fakeForge{t: t, byTag: func(repo forgeapi.RepoRef, tag string) (forgeapi.Release, error) {
				if repo.Selector == tc.old {
					return forgeapi.Release{}, &forgeapi.Error{Op: "ReleaseByTag", Family: tc.family, Code: forgeapi.CodeRepoRefStale, Kind: forgeapi.KindMoved, Moved: movedRepo(tc.family, tc.home)}
				}
				if repo.Selector != tc.home {
					t.Errorf("release read at %s, want %s or %s", repo.Selector, tc.old, tc.home)
				}
				return forgeapi.Release{TagName: tag, Assets: []forgeapi.Asset{{Name: asset}, {Name: "checksums.txt"}}}, nil
			}}
			e := newTestEngineClient(t, nil, srv.Client(), nil)
			log := slog.New(slog.DiscardHandler)
			e.inst.forges = forges{github: newForge(forgeapi.FamilyGitHub, reader, nil, log), gitlab: newForge(forgeapi.FamilyGitLab, reader, nil, log)}

			bins, checksum, err := e.inst.installRelease(t.Context(), "r", tc.ref, "v1.0.0", nil)

			if err != nil || len(bins) != 1 || checksum != checksumVerified {
				t.Fatalf("installRelease(%s) = %v, %q, %v; want r installed and verified against the checksum file", tc.ref, bins, checksum, err)
			}
			if len(asked) != 2 || !strings.HasPrefix(asked[0], tc.files) || !strings.HasPrefix(asked[1], tc.files) {
				t.Errorf("downloads asked %q, want the asset and checksum file under %s", asked, tc.files)
			}
		})
	}
}

// TestAnAssetNamedWithAPathIsNoAsset pins that a release asset whose name is
// not one file name, with either separator, is not listed, so no download URL or checksum lookup is
// built from it.
func TestAnAssetNamedWithAPathIsNoAsset(t *testing.T) {
	reader := &fakeForge{t: t, byTag: func(forgeapi.RepoRef, string) (forgeapi.Release, error) {
		return forgeapi.Release{TagName: "v1", Assets: []forgeapi.Asset{{Name: "bin/r.tar.gz"}, {Name: `bin\r.tar.gz`}, {Name: "../r.tar.gz"}, {Name: ".."}, {Name: "."}, {Name: ""}, {Name: "r.tar.gz"}}}, nil
	}}
	in := &installer{forges: forges{gitlab: newForge(forgeapi.FamilyGitLab, reader, nil, slog.New(slog.DiscardHandler))}}
	names, _, err := in.listReleaseAssets(t.Context(), releaseRef{Host: releaseHostGitLab, Path: "g/r"}, "v1")
	if err != nil || strings.Join(names, " ") != "r.tar.gz" {
		t.Errorf("listReleaseAssets = %q, %v; want only r.tar.gz", names, err)
	}
}

// staleOldHome is a reader whose old home answers one page and then a stale
// refusal naming o/r, and which reads every other repository through Client.
type staleOldHome struct {
	*forgeapi.Client
	calls int
}

func (s *staleOldHome) ListTags(ctx context.Context, repo forgeapi.RepoRef, opts ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Tag], error) {
	if repo.Selector != "old/r" {
		return s.Client.ListTags(ctx, repo, opts...)
	}
	if s.calls++; s.calls == 1 {
		return forgeapi.Page[forgeapi.Tag]{Items: []forgeapi.Tag{{Name: "v9.9.9"}}, Next: "p2"}, nil
	}
	return forgeapi.Page[forgeapi.Tag]{}, &forgeapi.Error{Op: "ListTags", Code: forgeapi.CodeRepoRefStale, Kind: forgeapi.KindMoved, Moved: movedRepo(forgeapi.FamilyGitHub, "o/r")}
}

// TestAStaleListErrorRestartsTheWalkAtTheNewHome pins, on forgeapi's fake
// github.com, that the new home is walked from its own first page.
func TestAStaleListErrorRestartsTheWalkAtTheNewHome(t *testing.T) {
	fake := githubFake(t, 150)
	f := newForge(forgeapi.FamilyGitHub, &staleOldHome{Client: fake.Client(t, "tok")}, nil, slog.New(slog.DiscardHandler))
	tags, err := f.tags(t.Context(), "old/r")
	if err != nil || len(tags) != 150 {
		t.Fatalf("tags(old/r) = %d tags, %v; want the new home's 150", len(tags), err)
	}
	for _, tag := range tags {
		if tag.Name == "v9.9.9" {
			t.Errorf("tags kept the old home's row %s", tag.Name)
		}
	}
	var pages []string
	for _, r := range fake.Requests() {
		if r.Route == "GET /repos/o/r/tags" {
			pages = append(pages, r.Query)
		}
	}
	if len(pages) != 2 {
		t.Fatalf("new home read with queries %q, want two pages", pages)
	}
	for i, q := range pages {
		v, err := url.ParseQuery(q)
		if page := v.Get("page"); err != nil || v.Get("per_page") != "100" || (i == 0 && page != "" && page != "1") || (i == 1 && page != "2") {
			t.Errorf("new home page %d read with query %q, want its own page %d", i+1, q, i+1)
		}
	}
}
