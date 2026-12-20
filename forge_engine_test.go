package toolbelt

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/forgeapi/v3/github/githubtest"
	"github.com/cplieger/forgeapi/v3/gitlab/gitlabtest"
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
	swapBarriers(t, nil, nil, func(path string, data []byte) (bool, error) {
		if filepath.Base(path) == "tools.json" {
			return false, enospc(path)
		}
		return realAtomicWrite(path, data)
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

// TestAPassedForgeapiClientServesTheReads drives the forge reads through a
// real *forgeapi.Client on forgeapi's fake github.com: the latest release,
// the asset listing and a tag walk across pages.
func TestAPassedForgeapiClientServesTheReads(t *testing.T) {
	fake := githubFake(t, listPageSize+50)
	e := engineReading(t, fake.Client(t, "tok"), nil)

	if got, err := e.versions.Latest(t.Context(), &Tool{Source: "release:github/o/r"}, nil); err != nil || got != "v2.0.0" {
		t.Errorf("Latest(release:github/o/r) = %q, %v; want v2.0.0", got, err)
	}
	assets, err := e.inst.listReleaseAssets(t.Context(), releaseRef{Host: releaseHostGitHub, Owner: "o", Repo: "r"}, "v2.0.0")
	if err != nil || strings.Join(assets, " ") != "r-linux-amd64.tar.gz checksums.txt" {
		t.Errorf("listReleaseAssets(o/r v2.0.0) = %v, %v; want both assets", assets, err)
	}
	got, err := e.versions.Latest(t.Context(), &Tool{Source: "aqua:o/r"}, &AquaPackage{VersionSource: "github_tag", VersionPrefix: "v"})
	if want := "v1.0." + strconv.Itoa(listPageSize+49); err != nil || got != want {
		t.Errorf("Latest(aqua:o/r, github_tag) = %q, %v; want %s from the second page", got, err, want)
	}
	if n := fake.Sent("GET /repos/o/r/tags"); n != 2 {
		t.Errorf("tag pages read = %d, want 2 at %d rows a page", n, listPageSize)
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

// TestADecodeFailureIsAnUpstreamFailure pins that a 2xx answer a real client
// cannot read as an answer is one a retry can clear, as a registry's is.
func TestADecodeFailureIsAnUpstreamFailure(t *testing.T) {
	fake := githubFake(t, 0)
	fake.Answer("GET /repos/o/r/releases/latest", http.StatusOK, nil, `<html>not an answer</html>`)
	e := engineReading(t, fake.Client(t, "tok"), nil)
	_, err := e.Add(t.Context(), &AddRequest{Name: "r", Source: "release:github/o/r"})
	if !errors.Is(err, ErrUpstream) {
		t.Errorf("Add with a latest release that does not decode = %v, want ErrUpstream", err)
	}
}

// TestAPassedGitLabClientServesTheReads drives the GitLab reads through a real
// *forgeapi.Client on forgeapi's fake gitlab.com: the release walk across
// pages, picked by version, and a release's links as its assets.
func TestAPassedGitLabClientServesTheReads(t *testing.T) {
	fake := gitlabtest.New(t)
	fake.Add(gitlabtest.Namespace{ID: 5, Path: "o", Name: "o", Kind: forgeapi.OwnerOrg})
	fake.AddProject(&gitlabtest.Project{ID: 42, Path: "o/r", Name: "r", DefaultBranch: "main", Visibility: "public"})
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range listPageSize + 50 {
		at := day.Add(time.Duration(i) * time.Hour)
		rel := &gitlabtest.Release{TagName: "v1.0." + strconv.Itoa(i), Commit: fmt.Sprintf("%040x", i+1), CreatedAt: at, ReleasedAt: at}
		if i == 7 {
			at = day.Add(1000 * time.Hour) // released last, a back-branch patch
			rel.ReleasedAt = at
			rel.Links = []gitlabtest.Link{{ID: 51, Name: "r-linux-amd64.tar.gz", URL: "https://gitlab.com/o/r/-/releases/v1.0.7/downloads/r-linux-amd64.tar.gz", LinkType: "package"}}
		}
		fake.Releases.Add(42, rel)
	}
	dir := t.TempDir()
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), GitLab: fake.Client(t, "glpat-tok"), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })

	want := "v1.0." + strconv.Itoa(listPageSize+49)
	if got, err := e.versions.Latest(t.Context(), &Tool{Source: "release:gitlab/o/r"}, nil); err != nil || got != want {
		t.Errorf("Latest(release:gitlab/o/r) = %q, %v; want %s, the highest version across both pages", got, err, want)
	}
	if n := fake.Sent("GET /projects/o%2Fr/releases"); n != 2 {
		t.Errorf("release pages read = %d, want 2 at %d rows a page", n, listPageSize)
	}
	assets, err := e.inst.listReleaseAssets(t.Context(), releaseRef{Host: releaseHostGitLab, Owner: "o", Repo: "r"}, "v1.0.7")
	if err != nil || strings.Join(assets, " ") != "r-linux-amd64.tar.gz" {
		t.Errorf("listReleaseAssets(o/r v1.0.7) = %v, %v; want the release's link", assets, err)
	}
}

// TestShutdownClosesTheAnonymousClients pins that Shutdown releases the
// clients the engine opened itself.
func TestShutdownClosesTheAnonymousClients(t *testing.T) {
	dir := t.TempDir()
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []*forge{e.forges.github, e.forges.gitlab} {
		if _, err := f.reader(t.Context()); err != nil {
			t.Fatalf("%s reader = %v", f.name, err)
		}
	}
	shutdownForTest(t, e)
	for _, f := range []*forge{e.forges.github, e.forges.gitlab} {
		if f.anon != nil {
			t.Errorf("%s anonymous client still held after Shutdown", f.name)
		}
	}
}
