package toolbelt

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestChoose pins the rule of design-waiting-time: the maker's newest is the
// upper limit, the highest version below it that is old enough is taken, and a
// row never goes back because of the wait.
func TestChoose(t *testing.T) {
	now := time.Date(2027, 1, 7, 10, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	listed := []offer{
		{version: "v3.0.0", out: ago(40 * day)}, // above what the maker calls the newest
		{version: "v2.2.0", out: ago(day)},
		{version: "v2.1.1", out: ago(4 * day), withdrawn: true},
		{version: "v2.1.0", out: ago(5 * day)},
		{version: "v2.0.9", out: ago(4 * day)},
		{version: "v2.1.2"},
		{version: "v1.0.0", out: ago(400 * day)},
	}
	for name, tc := range map[string]struct {
		newest, row, take, waiting string
		offers                     []offer
		until                      time.Time
		young                      bool
	}{
		"the newest waits, the highest old enough is taken": {newest: "v2.2.0", row: "v1.0.0", take: "v2.1.0", waiting: "v2.2.0", until: now.Add(2 * day)},
		"nothing newer is old enough":                       {newest: "v2.2.0", row: "v2.1.0", take: "v2.1.0", waiting: "v2.2.0", until: now.Add(2 * day)},
		"the row is past what is old enough":                {newest: "v2.2.0", row: "v2.1.5", take: "v2.1.5", waiting: "v2.2.0", until: now.Add(2 * day)},
		"the newest is old enough":                          {newest: "v2.1.0", row: "v1.0.0", take: "v2.1.0"},
		"exactly old enough":                                {newest: "v9.0.0", row: "v1.0.0", take: "v9.0.0", offers: []offer{{version: "v9.0.0", out: ago(3 * day)}}},
		"a second too young":                                {newest: "v9.0.0", row: "v1.0.0", take: "v1.0.0", waiting: "v9.0.0", until: now.Add(time.Second), offers: []offer{{version: "v9.0.0", out: ago(3*day - time.Second)}}},
		"the maker went back to an older one":               {newest: "v2.1.0", row: "v2.2.0", take: "v2.1.0"},
		"the maker went back to one just published":         {newest: "v2.2.0", row: "v2.3.0", take: "v2.3.0", waiting: "v2.2.0", until: now.Add(2 * day)},
		"a first install":                                   {newest: "v2.2.0", take: "v2.1.0", waiting: "v2.2.0", until: now.Add(2 * day)},
		"a first install of a new project":                  {newest: "v2.2.0", young: true, offers: []offer{{version: "v2.2.0", out: ago(day)}}},
	} {
		offers := tc.offers
		if offers == nil {
			offers = listed
		}
		d, err := choose(tc.newest, tc.row, ordering{}, offers, 3*day, offer{}, now)
		if tc.young {
			if !errors.Is(err, errTooYoung) || !strings.Contains(err.Error(), "min_release_age_days") {
				t.Errorf("%s: %v, want errTooYoung with the way out", name, err)
			}
			continue
		}
		if err != nil || d.take != tc.take || d.waiting != tc.waiting || !d.until.Equal(tc.until) {
			t.Errorf("%s: %+v, %v; want %s, and %q until %s", name, d, err, tc.take, tc.waiting, tc.until)
		}
	}
}

// Prereleases count their number as each source's own rules do, and builds of
// one version by their date.
func TestChoose_AmongPrereleases(t *testing.T) {
	now := time.Date(2027, 1, 7, 10, 0, 0, 0, time.UTC)
	ago := func(days int) time.Time { return now.Add(-time.Duration(days) * day) }
	for name, tc := range map[string]struct {
		by           ordering
		newest, take string
		offers       []offer
	}{
		"a counter": {
			newest: "v2.0.0-rc11", take: "v2.0.0-rc10",
			offers: []offer{{version: "v2.0.0-rc11", out: ago(1)}, {version: "v2.0.0-rc9", out: ago(9)}, {version: "v2.0.0-rc10", out: ago(5)}},
		},
		"a build named by its commit": {
			newest: "v2.0.0-0aaaaaa-nightly", take: "v2.0.0-1bbbbbb-nightly",
			offers: []offer{{version: "v2.0.0-0aaaaaa-nightly", out: ago(1)}, {version: "v2.0.0-fffffff-nightly", out: ago(9)}, {version: "v2.0.0-1bbbbbb-nightly", out: ago(5)}},
		},
		"Python's dev releases": {
			by: ordering{python: true}, newest: "2.0.0a1", take: "2.0.0.dev10",
			offers: []offer{{version: "2.0.0a1", out: ago(1)}, {version: "2.0.0.dev10", out: ago(5)}, {version: "2.0.0.dev9", out: ago(6)}, {version: "1.9.0.post1", out: ago(4)}},
		},
	} {
		d, err := choose(tc.newest, "1.0.0", tc.by, tc.offers, 3*day, offer{}, now)
		if err != nil || d.take != tc.take || d.waiting != tc.newest {
			t.Errorf("%s: %+v, %v; want %s while %s waits", name, d, err, tc.take, tc.newest)
		}
	}
}

// Where the source gives no date, a version waits from the day the engine first
// saw it, and a newer one does not push it out.
func TestChoose_BySight(t *testing.T) {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	var seen offer
	row := "v1.0.0"
	for _, step := range []struct {
		after                 time.Duration
		newest, take, waiting string
	}{
		{0, "v1.1.0", "v1.0.0", "v1.1.0"},
		{day, "v1.2.0", "v1.0.0", "v1.1.0"},
		{3 * day, "v1.3.0", "v1.1.0", "v1.3.0"},
		{5 * day, "v1.3.0", "v1.1.0", "v1.3.0"},
		{6 * day, "v1.3.0", "v1.3.0", ""},
	} {
		d, err := choose(step.newest, row, ordering{}, nil, 3*day, seen, start.Add(step.after))
		if err != nil || d.take != step.take || d.waiting != step.waiting {
			t.Fatalf("after %s with %s out: %+v, %v; want %s taken and %q waiting", step.after, step.newest, d, err, step.take, step.waiting)
		}
		row, seen = d.take, d.seen
	}
	// A version seen long ago that is no longer between the row and the newest.
	if d := chooseBySight("v2.0.0", "v1.5.0", ordering{}, 3*day, offer{version: "v1.4.0", out: start}, start.Add(30*day)); d.take != "v1.5.0" || d.seen.version != "v2.0.0" {
		t.Errorf("a stale sight: %+v, want the wait to begin anew", d)
	}
	if d := chooseBySight("v2.0.0", "", ordering{}, 3*day, offer{}, start); d.take != "v2.0.0" || !d.undated {
		t.Errorf("a first install: %+v, want the newest, marked", d)
	}
}

// TestOffers_ReadsEachSourcesOwnDates pins which clock counts for each source
// and what is left out: drafts, foreign prereleases, withdrawn versions.
func TestOffers_ReadsEachSourcesOwnDates(t *testing.T) {
	routes := map[string]string{
		"api.github.com/repos/o/r/releases": `[{"tag_name":"v3.0.0-rc.1","prerelease":true,"published_at":"2027-01-03T00:00:00Z","assets":[{"name":"r.gz"}]},{"tag_name":"nightly","prerelease":true,"published_at":"2027-01-03T00:00:00Z"},
			{"tag_name":"v2.5.0","prerelease":true,"published_at":"2027-01-03T00:00:00Z","assets":[{"name":"r.gz"}]},{"tag_name":"v9.0.0","draft":true},
			{"tag_name":"v2.0.0","created_at":"2020-01-01T00:00:00Z","published_at":"2027-01-02T00:00:00Z"}]`,
		"api.github.com/repos/o/old/releases":             `[{"tag_name":"v1.9.0","published_at":"2027-01-01T00:00:00Z"}]`,
		"api.github.com/repos/o/old/releases/tags/v2.0.0": `{"tag_name":"v2.0.0","published_at":"2027-01-02T00:00:00Z"}`,
		"gitlab.com/api/v4/projects/o%2Fr/releases":       `[{"tag_name":"v2.0.0","created_at":"2027-01-02T00:00:00Z","released_at":"2020-01-01T00:00:00Z"}]`,
		"registry.npmjs.org/@o%2Fx": `{"name":"@o/x","versions":{"2.0.0":{"deprecated":false},"1.0.0":{"deprecated":"use 2"},"3.0.0-rc.1":{}},"readme":"x",
			"time":{"created":"2020-01-01T00:00:00Z","modified":"2027-01-05T00:00:00Z","0.9.0":"2020-01-01T00:00:00Z","1.0.0":"2026-01-01T00:00:00Z","2.0.0":"2027-01-02T00:00:00.000Z","3.0.0-rc.1":"2027-01-03T00:00:00Z"}}`,
		"pypi.org/pypi/x/json": `{"info":{"version":"2.0.0"},"releases":{"2.0.0":[{"upload_time_iso_8601":"2027-01-01T00:00:00.5Z"},{"upload_time_iso_8601":"2027-01-02T00:00:00Z"}],
			"1.0.0":[{"upload_time_iso_8601":"2026-01-01T00:00:00Z","yanked":true}],"3.0.0rc1":[{"upload_time_iso_8601":"2027-01-03T00:00:00Z"}]}}`,
		"crates.io/api/v1/crates/x":      `{"versions":[{"num":"2.0.0","created_at":"2027-01-02T00:00:00Z"},{"num":"1.0.0","created_at":"2026-01-01T00:00:00Z","yanked":true}]}`,
		"nodejs.org/dist/index.json":     `[{"version":"v2.0.0","date":"2027-01-01"},{"version":"v3.0.0-alpha.1","date":"2027-01-03"}]`,
		"go.dev/dl/":                     `[{"version":"go2.0.0"}]`,
		"api.github.com/repos/o/t/tags":  `[{"name":"v2.0.0"}]`,
		"proxy.golang.org/o/m/@v/v2.zip": ``,
	}
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := routes[r.Host+r.URL.EscapedPath()]
		if !ok {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, body)
	}))
	second := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		aq             *AquaPackage
		source, newest string
		finished       []string // the versions offered without Prereleases
		all            []string
	}{
		{source: "release:github/o/r", newest: "v2.0.0", finished: []string{"v2.0.0"}, all: []string{"v2.0.0", "v2.5.0", "v3.0.0-rc.1"}},
		{source: "aqua:o/r", aq: &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r.gz", Format: "gz", Files: []AquaFile{{Name: "r"}}}, newest: "v2.0.0", finished: []string{"v2.0.0"}, all: []string{"v2.0.0", "v2.5.0", "v3.0.0-rc.1"}},
		{source: "release:github/o/old", newest: "v2.0.0", finished: []string{"v1.9.0", "v2.0.0"}, all: []string{"v1.9.0", "v2.0.0"}},
		{source: "release:gitlab/o/r", newest: "v2.0.0", finished: []string{"v2.0.0"}, all: []string{"v2.0.0"}},
		{source: "npm:@o/x", newest: "2.0.0", finished: []string{"1.0.0 withdrawn", "2.0.0"}, all: []string{"1.0.0 withdrawn", "2.0.0", "3.0.0-rc.1"}},
		{source: "pip:x", newest: "2.0.0", finished: []string{"1.0.0 withdrawn", "2.0.0"}, all: []string{"1.0.0 withdrawn", "2.0.0", "3.0.0rc1"}},
		{source: "cargo:x", newest: "2.0.0", finished: []string{"1.0.0 withdrawn", "2.0.0"}, all: []string{"1.0.0 withdrawn", "2.0.0"}},
		{source: "aqua:nodejs/node", newest: "v2.0.0", finished: []string{"v2.0.0"}, all: []string{"v2.0.0", "v3.0.0-alpha.1"}},
		{source: "aqua:golang/go", newest: "go2.0.0"},
		{source: "aqua:o/t", aq: &AquaPackage{VersionSource: "github_tag"}, newest: "v2.0.0"},
		{source: "go:o/m", newest: "v2.0.0"},
	} {
		for _, pre := range []bool{false, true} {
			got, err := newTestVersionResolver(srv.Client()).offers(t.Context(), tc.source, pre, tc.aq, tc.newest, time.Time{})
			if err != nil {
				t.Errorf("%s: %v", tc.source, err)
				continue
			}
			var names []string
			for _, o := range got {
				if o.version == tc.newest && !o.out.Equal(second) {
					t.Errorf("%s: %s is out since %s, want %s", tc.source, o.version, o.out, second)
				}
				name := o.version
				if o.withdrawn {
					name += " withdrawn"
				}
				names = append(names, name)
			}
			slices.Sort(names)
			want := tc.finished
			if pre {
				want = tc.all
			}
			if !slices.Equal(names, want) {
				t.Errorf("%s, prereleases %v: %q, want %q", tc.source, pre, names, want)
			}
		}
	}
}

// waitingEngine has the npm tool x at 1.0.0 while its registry has 1.1.0 out
// for five days and 1.2.0 for one.
func waitingEngine(t *testing.T, days int) (e *Engine, argv string) {
	t.Helper()
	argv = fakeNpm(t)
	at := func(ago time.Duration) string { return time.Now().Add(-ago).UTC().Format(time.RFC3339) }
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Host + r.URL.Path {
		case "registry.npmjs.org/x/latest":
			fmt.Fprint(w, `{"version":"1.2.0"}`)
		case "registry.npmjs.org/x":
			fmt.Fprintf(w, `{"versions":{"1.0.0":{},"1.1.0":{},"1.2.0":{}},"time":{"1.0.0":%q,"1.1.0":%q,"1.2.0":%q}}`, at(90*day), at(5*day), at(day))
		default:
			http.NotFound(w, r)
		}
	}))
	e = newTestEngineClient(t, &Catalog{
		Entries:  map[string]CatalogEntry{"x": {Name: "x", Source: "npm:x"}},
		Backends: map[string]string{SourceNpm: ""},
	}, srv.Client(), nil)
	if err := e.SetSettings(Settings{MinReleaseAgeDays: days}); err != nil {
		t.Fatal(err)
	}
	return e, argv
}

func runUpdate(t *testing.T, e *Engine, names ...string) *Job {
	t.Helper()
	job, err := e.Update(names...)
	if err != nil {
		t.Fatal(err)
	}
	final := waitJob(t, e, job.ID)
	if final.State != JobDone {
		t.Fatalf("update = %s %s", final.State, final.Error)
	}
	return final
}

// TestUpdate_HoldsAYoungVersionBack pins the wait through the whole engine: what
// is installed, what npm may bring along, what the row and the job say, and that
// a person who asks for the one tool gets the newest at once.
func TestUpdate_HoldsAYoungVersionBack(t *testing.T) {
	e, argv := waitingEngine(t, 3)
	job, err := e.Add(t.Context(), &AddRequest{Name: "x", Version: "1.0.0", AllowScripts: true})
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, e, job.ID)

	final := runUpdate(t, e)
	row := rowOf(t, e)
	if row.InstalledVersion != "1.1.0" || row.Latest != "" || row.WaitingVersion != "1.2.0" {
		t.Errorf("row = %s, latest %q, waiting %q; want 1.1.0 with 1.2.0 waiting", row.InstalledVersion, row.Latest, row.WaitingVersion)
	}
	if left := time.Until(time.UnixMilli(int64(row.WaitingUntil))); left < 47*time.Hour || left > 48*time.Hour {
		t.Errorf("1.2.0 waits another %s, want two days", left)
	}
	if out := strings.Join(final.OutputTail, "\n"); !strings.Contains(out, "x: 1.2.0 waits until ") {
		t.Errorf("output = %q, want the wait told", out)
	}
	before := func() time.Time {
		t.Helper()
		calls := readArgv(t, argv)
		last := calls[len(calls)-1]
		_, after, ok := strings.Cut(last, "--before=")
		if !ok {
			t.Fatalf("npm %s: want --before", last)
		}
		at, err := time.Parse(time.RFC3339, strings.Fields(after)[0])
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	if ago := time.Since(before()); ago < 3*day-time.Minute || ago > 3*day+time.Minute {
		t.Errorf("npm may bring what is %s old, want three days", ago)
	}

	runUpdate(t, e, "x")
	if row = rowOf(t, e); row.InstalledVersion != "1.2.0" || row.WaitingVersion != "" || row.Latest != "" {
		t.Errorf("after an update by name: %s, waiting %q, latest %q; want 1.2.0 alone", row.InstalledVersion, row.WaitingVersion, row.Latest)
	}
	if ago := time.Since(before()); ago < day-2*time.Minute || ago > day {
		t.Errorf("npm may bring what is %s old, want the day of 1.2.0 itself", ago)
	}
}

func TestUpdate_WaitsForNothingByDefault(t *testing.T) {
	e, argv := waitingEngine(t, 0)
	job, err := e.Add(t.Context(), &AddRequest{Name: "x", AllowScripts: true})
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, e, job.ID)
	if row := rowOf(t, e); row.InstalledVersion != "1.2.0" || row.WaitingVersion != "" {
		t.Errorf("row = %s, waiting %q; want the newest", row.InstalledVersion, row.WaitingVersion)
	}
	if calls := readArgv(t, argv); strings.Contains(strings.Join(calls, " "), "--before") {
		t.Errorf("npm %q: want no limit", calls)
	}
}

func TestAdd_TakesTheNewestVersionOldEnough(t *testing.T) {
	e, _ := waitingEngine(t, 3)
	job, err := e.Add(t.Context(), &AddRequest{Name: "x", AllowScripts: true})
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, e, job.ID)
	if row := rowOf(t, e); row.InstalledVersion != "1.1.0" {
		t.Errorf("installed %s, want 1.1.0", row.InstalledVersion)
	}
}

func TestSettings_AreKeptInTheToolList(t *testing.T) {
	e, _ := waitingEngine(t, 3)
	if got, err := e.Settings(); err != nil || got.MinReleaseAgeDays != 3 {
		t.Errorf("Settings = %+v, %v; want 3 days", got, err)
	}
	for _, days := range []int{-1, 366} {
		if err := e.SetSettings(Settings{MinReleaseAgeDays: days}); err == nil {
			t.Errorf("%d days are taken, want them refused", days)
		}
		if _, err := ParseManifest([]byte(fmt.Sprintf(`{"version":%d,"tools":{},"min_release_age_days":%d}`, ManifestVersion, days))); err == nil {
			t.Errorf("a tools.json with %d days is taken, want it refused", days)
		}
	}
	if err := e.SetSettings(Settings{}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(e.store.manifestPath); err != nil || strings.Contains(string(data), "min_release_age_days") {
		t.Errorf("tools.json = %s, %v; want no word of a wait of 0", data, err)
	}
}

// A lookup that cannot tell a version's age updates nothing: a registry in
// trouble must not switch the wait off.
func TestUpdate_AFailedDateLookupTakesNothing(t *testing.T) {
	v := newTestVersionResolver(&http.Client{Transport: handlerTransport(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/latest") {
			fmt.Fprint(w, `{"version":"2.0.0"}`)
			return
		}
		http.Error(w, "no", http.StatusForbidden)
	})})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if d, err := v.Choose(ctx, &Tool{Source: "npm:x", Version: "1.0.0"}, nil, 3*day, offer{}); err == nil || d.take != "" {
		t.Errorf("Choose = %+v, %v; want an error alone", d, err)
	}
}

// crates.io answers 403 to Go's own client name, so each read of a registry
// carries another.
func TestRegistryReads_NameTheClient(t *testing.T) {
	v := newTestVersionResolver(&http.Client{Transport: handlerTransport(func(w http.ResponseWriter, r *http.Request) {
		if name := r.UserAgent(); name == "" || strings.HasPrefix(name, "Go-http-client") {
			http.Error(w, "name yourself", http.StatusForbidden)
			return
		}
		fmt.Fprint(w, `{"crate":{"max_stable_version":"1.0.0"},"info":{"version":"1.0.0"},"version":"1.0.0"}`)
	})})
	for _, source := range []string{"cargo:x", "pip:x", "npm:x"} {
		if got, err := v.Latest(t.Context(), &Tool{Source: source}, nil); err != nil || got != "1.0.0" {
			t.Errorf("%s: Latest = %q, %v; want 1.0.0", source, got, err)
		}
	}
}
