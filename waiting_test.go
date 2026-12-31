package toolbelt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/forgeapi/v3"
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
		var until time.Time
		if d.waiting != "" {
			until = d.since.Add(3 * day)
		}
		if err != nil || d.take != tc.take || d.waiting != tc.waiting || !until.Equal(tc.until) {
			t.Errorf("%s: %+v, %v; want %s, and %q until %s", name, d, err, tc.take, tc.waiting, tc.until)
		}
	}
}

// Prereleases count their number as each source's own rules do, and builds of
// one version by their date. Some makers write finished versions like prereleases.
func TestChoose_AmongPrereleases(t *testing.T) {
	now := time.Date(2027, 1, 7, 10, 0, 0, 0, time.UTC)
	ago := func(days int) time.Time { return now.Add(-time.Duration(days) * day) }
	built := func(version string, days int) offer { return offer{version: version, out: ago(days), made: ago(days)} }
	for name, tc := range map[string]struct {
		by                ordering
		newest, row, take string
		offers            []offer
	}{
		"the row's own build": {
			newest: "v2.0.0-0aaaaaa-nightly", row: "v2.0.0-1bbbbbb-nightly", take: "v2.0.0-1bbbbbb-nightly",
			offers: []offer{built("v2.0.0-0aaaaaa-nightly", 1), built("v2.0.0-1bbbbbb-nightly", 5), built("v2.0.0-fffffff-nightly", 9)},
		},
		"a build whose file was replaced later": {
			newest: "v2.0.0-0aaaaaa-nightly", row: "v2.0.0-1bbbbbb-nightly", take: "v2.0.0-1bbbbbb-nightly",
			offers: []offer{built("v2.0.0-0aaaaaa-nightly", 1), built("v2.0.0-1bbbbbb-nightly", 5), {version: "v2.0.0-fffffff-nightly", out: ago(4), made: ago(9)}},
		},
		"a registry's repair of an older one": {
			newest: "2.1.0", row: "2.0.0-rc.2", take: "2.0.0-rc.2",
			offers: []offer{{version: "2.1.0", out: ago(1)}, {version: "2.0.0-rc.1", out: ago(5)}, {version: "2.0.0-rc.2", out: ago(9)}},
		},
		"finished versions with a word": {
			by: ordering{odd: true}, newest: "4.7.2-stable", row: "4.7.0-stable", take: "4.7.1-stable",
			offers: []offer{{version: "4.7.2-stable", out: ago(1)}, {version: "4.6.3-stable", out: ago(4)}, {version: "4.7.1-stable", out: ago(5)}, {version: "4.7.0-stable", out: ago(20)}},
		},
		"finished versions with a letter": {
			by: ordering{odd: true}, newest: "3.8b", row: "3.7b", take: "3.8a",
			offers: []offer{built("3.8b", 1), built("3.8a", 5), built("3.8", 20), built("3.7b", 40)},
		},
		"a counter": {
			newest: "v2.0.0-rc11", take: "v2.0.0-rc10",
			offers: []offer{{version: "v2.0.0-rc11", out: ago(1)}, {version: "v2.0.0-rc9", out: ago(9)}, {version: "v2.0.0-rc10", out: ago(5)}},
		},
		"a build named by its commit": {
			newest: "v2.0.0-0aaaaaa-nightly", take: "v2.0.0-1bbbbbb-nightly",
			offers: []offer{built("v2.0.0-0aaaaaa-nightly", 1), built("v2.0.0-fffffff-nightly", 9), built("v2.0.0-1bbbbbb-nightly", 5)},
		},
		"Python's dev releases": {
			by: ordering{python: true}, newest: "2.0.0a1", take: "2.0.0.dev10",
			offers: []offer{{version: "2.0.0a1", out: ago(1)}, {version: "2.0.0.dev10", out: ago(5)}, {version: "2.0.0.dev9", out: ago(6)}, {version: "1.9.0.post1", out: ago(4)}},
		},
	} {
		d, err := choose(tc.newest, cmp.Or(tc.row, "1.0.0"), tc.by, tc.offers, 3*day, offer{}, now)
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
	// A row above every version of the maker, which a wrong tag left there.
	if d := chooseBySight("1.151.1", "translation/20172701.01", ordering{}, 3*day, offer{version: "1.151.0", out: start}, start.Add(4*day)); d.take != "1.151.0" || d.waiting != "1.151.1" {
		t.Errorf("a row above the newest: %+v, want what has waited its time taken", d)
	}
	if d := chooseBySight("v2.0.0", "", ordering{}, 3*day, offer{}, start); d.take != "v2.0.0" || !d.undated {
		t.Errorf("a first install: %+v, want the newest, marked", d)
	}
}

// A list can end before the first version that is old enough, so the one that
// waits longest is remembered, and taken on its day although newer ones wait.
func TestChoose_RemembersWhatIsDueFirst(t *testing.T) {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	out := func(version string, days int) offer {
		return offer{version: version, out: start.Add(time.Duration(days) * day)}
	}
	var seen offer
	row := "v1.0.0"
	for i, step := range []struct {
		offers     []offer // the first is the newest
		take, seen string
	}{
		{[]offer{out("v1.1.0", 0)}, "v1.0.0", "v1.1.0"},
		{[]offer{out("v1.3.0", 1), out("v1.2.0", 1), out("v1.1.0", 0)}, "v1.0.0", "v1.1.0"},
		{[]offer{out("v1.4.0", 2), out("v1.3.0", 1)}, "v1.0.0", "v1.3.0"}, // v1.1.0 is gone
		{[]offer{out("v1.5.0", 3), out("v1.4.0", 2)}, "v1.0.0", "v1.4.0"},
		{[]offer{out("v1.6.0", 4), out("v1.4.0", 2)}, "v1.0.0", "v1.4.0"},
		{[]offer{out("v1.7.0", 5), out("v1.4.0", 2)}, "v1.4.0", ""},
		{[]offer{out("v1.7.0", 5), out("v1.4.0", 2)}, "v1.4.0", "v1.7.0"},
	} {
		d, err := choose(step.offers[0].version, row, ordering{}, step.offers, 3*day, seen, start.Add(time.Duration(i)*day))
		if err != nil || d.take != step.take || d.seen.version != step.seen {
			t.Fatalf("day %d: %+v, %v; want %s taken and %q remembered", i, d, err, step.take, step.seen)
		}
		row, seen = d.take, d.seen
	}
}

// fakeSources answers each host and path of routes, 404 for any other.
func fakeSources(t *testing.T, routes map[string]string) *versionResolver {
	t.Helper()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := routes[r.Host+r.URL.EscapedPath()]
		switch {
		case !ok:
			http.NotFound(w, r)
		case body == "refused":
			http.Error(w, "no", http.StatusForbidden)
		default:
			fmt.Fprint(w, body)
		}
	}))
	return newTestVersionResolver(srv.Client())
}

// TestChoose_TakesNothingThatIsNoLongerOffered pins what a version seen some
// days ago must still be on its day: listed, not retracted, a tag that is there.
func TestChoose_TakesNothingThatIsNoLongerOffered(t *testing.T) {
	aq := &AquaPackage{VersionSource: "github_tag"}
	const (
		mod  = "proxy.golang.org/example.com/m/@v/"
		tags = "api.github.com/repos/o/t/tags"
	)
	seen := offer{version: "v1.1.0", out: time.Now().Add(-4 * day)}
	for name, tc := range map[string]struct {
		routes map[string]string
		source string
		aq     *AquaPackage
		seen   offer
		pre    bool
		row    string // v1.0.0 for none
		take   string
	}{
		"a Go version that is there": {source: "go:example.com/m", take: "v1.1.0", routes: map[string]string{
			mod + "list": "v1.0.0\nv1.1.0\nv1.2.0\n", mod + "v1.2.0.mod": "module example.com/m\n", mod + "v1.1.0.mod": "module example.com/m\n",
		}},
		"a retracted one": {source: "go:example.com/m", take: "v1.0.0", routes: map[string]string{
			mod + "list": "v1.0.0\nv1.1.0\nv1.2.0\n", mod + "v1.2.0.mod": "module example.com/m\nretract v1.1.0\n",
		}},
		"a commit of a module without tags": {source: "go:example.com/m", pre: true, row: "v0.0.0-20260101000000-aaaaaaaaaaaa", seen: offer{version: "v0.0.0-20260102000000-bbbbbbbbbbbb", out: seen.out}, take: "v0.0.0-20260102000000-bbbbbbbbbbbb", routes: map[string]string{
			mod + "list": "", "proxy.golang.org/example.com/m/@latest": `{"Version":"v0.0.0-20260103000000-cccccccccccc"}`, mod + "v0.0.0-20260103000000-cccccccccccc.mod": "module example.com/m\n",
		}},
		"one that go install refuses": {source: "go:example.com/m", take: "v1.0.0", routes: map[string]string{
			mod + "list": "v1.0.0\nv1.1.0\nv1.2.0\n", mod + "v1.2.0.mod": "module example.com/m\n", mod + "v1.1.0.mod": "module example.com/m\nreplace a.example/b => ../b\n",
		}},
		"a tag that is there": {source: "aqua:o/t", aq: aq, take: "v1.1.0", routes: map[string]string{tags: `[{"name":"v1.2.0"},{"name":"v1.1.0"}]`}},
		"a tag taken back":    {source: "aqua:o/t", aq: aq, take: "v1.0.0", routes: map[string]string{tags: `[{"name":"v1.2.0"},{"name":"v1.0.0"}]`}},
		"a Go release":        {source: "aqua:golang/go", row: "go1.0.0", take: "go1.1.0", seen: offer{version: "go1.1.0", out: seen.out}, routes: map[string]string{"go.dev/dl/": `[{"version":"go1.2.0"},{"version":"go1.1.0"}]`}},
		"a prerelease from before the switch went off": {source: "aqua:o/t", aq: aq, take: "v1.0.0", seen: offer{version: "v1.1.0-rc.1", out: seen.out}, routes: map[string]string{tags: `[{"name":"v1.2.0"},{"name":"v1.1.0-rc.1"}]`}},
		"a prerelease with the switch on":              {source: "aqua:o/t", aq: aq, pre: true, take: "v1.1.0-rc.1", seen: offer{version: "v1.1.0-rc.1", out: seen.out}, routes: map[string]string{tags: `[{"name":"v1.2.0"},{"name":"v1.1.0-rc.1"}]`}},
		"one seen in the future":                       {source: "aqua:o/t", aq: aq, take: "v1.0.0", seen: offer{version: "v1.1.0", out: time.Now().Add(400 * day)}, routes: map[string]string{tags: `[{"name":"v1.2.0"},{"name":"v1.1.0"}]`}},
	} {
		before := tc.seen
		if before.version == "" {
			before = seen
		}
		row := cmp.Or(tc.row, "v1.0.0")
		d, err := fakeSources(t, tc.routes).Choose(t.Context(), &Tool{Source: tc.source, Version: row, Prereleases: new(tc.pre)}, tc.aq, 3*day, before)
		if err != nil || d.take != tc.take {
			t.Errorf("%s: %+v, %v; want %s", name, d, err, tc.take)
		}
		if tc.take == row && (d.waiting == before.version || time.Since(d.since) > time.Minute) {
			t.Errorf("%s: %+v; want the newest to wait from now on", name, d)
		}
	}
}

// TestForgeOffers pins which releases of a repository an update may take while
// the newest waits, and since when each counts as out.
func TestForgeOffers(t *testing.T) {
	const repo = "api.github.com/repos/o/r/releases"
	release := func(tag, published, changed string) string {
		return fmt.Sprintf(`{"tag_name":%q,"published_at":%q,"assets":[{"name":"r.gz","updated_at":%q}]}`, tag, published, changed)
	}
	aq := &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r.gz", Format: "gz", Files: []AquaFile{{Name: "r"}}}
	first := `{"tag_name":"v2.0.0","published_at":"2027-01-05T00:00:00Z","assets":[{"name":"r.gz","updated_at":"2027-01-05T00:00:00Z"},{"name":"r.sbom","updated_at":"2027-01-09T00:00:00Z"}]}`
	list := "[" + strings.Join([]string{
		first,
		release("v1.9.0", "2027-01-01T00:00:00Z", "2027-01-04T00:00:00Z"),
		release("cli-v1.8.0", "2027-01-01T00:00:00Z", "2027-01-01T00:00:00Z"),
		`{"tag_name":"v1.7.0","published_at":"2027-01-01T00:00:00Z","assets":[{"name":"r.sbom"}]}`,
	}, ",") + "]"
	at := func(d int) time.Time { return time.Date(2027, 1, d, 0, 0, 0, 0, time.UTC) }
	q := func(seen string) *offerQuery {
		return &offerQuery{source: "aqua:o/r", aq: aq, newest: "v2.0.0", seen: seen, cutoff: at(2)}
	}
	for name, tc := range map[string]struct {
		routes map[string]string
		seen   string
		want   []offer
		fails  bool
	}{
		"another product, no file, a replaced file": {routes: map[string]string{repo: list}, want: []offer{{version: "v2.0.0", out: at(5)}, {version: "v1.9.0", out: at(4)}}},
		"the remembered one is past the list": {
			routes: map[string]string{repo: "[" + first + "]", repo + "/tags/v1.5.0": release("v1.5.0", "2027-01-01T00:00:00Z", "2027-01-01T00:00:00Z")}, seen: "v1.5.0",
			want: []offer{{version: "v2.0.0", out: at(5)}, {version: "v1.5.0", out: at(1)}},
		},
		"the remembered one is gone":         {routes: map[string]string{repo: "[" + first + "]"}, seen: "v1.5.0", want: []offer{{version: "v2.0.0", out: at(5)}}},
		"the remembered one is not readable": {routes: map[string]string{repo: "[" + first + "]", repo + "/tags/v1.5.0": "refused"}, seen: "v1.5.0", fails: true},
		"the newest is not readable":         {routes: map[string]string{repo: "[]", repo + "/tags/v2.0.0": "refused"}, fails: true},
		"the newest is a tag alone":          {routes: map[string]string{repo: "[]"}},
	} {
		got, err := fakeSources(t, tc.routes).offers(t.Context(), q(tc.seen))
		if (err != nil) != tc.fails || !slices.EqualFunc(got, tc.want, func(a, b offer) bool { return a.version == b.version && a.out.Equal(b.out) }) {
			t.Errorf("%s: %+v, %v; want %+v", name, got, err, tc.want)
		}
	}
}

// The walk goes back page by page to the first release that is old enough and not
// below the row, and ends after ten pages where there is none.
func TestForgeOffers_ReadsBackToTheFirstOldEnough(t *testing.T) {
	cutoff := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	young := cutoff.Add(time.Hour)
	for name, tc := range map[string]struct {
		pages []forgeapi.Release // one a page, the last again and again
		row   string
		want  int
	}{
		"the third":                         {row: "v1.0.0", want: 3, pages: []forgeapi.Release{{TagName: "v2.0.0", PublishedAt: young}, {TagName: "v1.9.0", PublishedAt: young}, {TagName: "v1.8.0", PublishedAt: cutoff}}},
		"a repair of an older line first":   {row: "v1.0.0", want: 3, pages: []forgeapi.Release{{TagName: "v2.0.0", PublishedAt: young}, {TagName: "v0.9.1", PublishedAt: cutoff}, {TagName: "v1.1.0", PublishedAt: cutoff}}},
		"the row itself":                    {row: "v1.9.0", want: 2, pages: []forgeapi.Release{{TagName: "v2.0.0", PublishedAt: young}, {TagName: "v1.9.0", PublishedAt: cutoff}}},
		"the row is younger than the wait":  {row: "v1.9.0", want: 3, pages: []forgeapi.Release{{TagName: "v2.0.0", PublishedAt: young}, {TagName: "v1.9.0", PublishedAt: young}, {TagName: "v1.8.0", PublishedAt: cutoff}}},
		"none":                              {row: "v1.0.0", want: olderReleasePages, pages: []forgeapi.Release{{TagName: "v2.0.0", PublishedAt: young}}},
		"a first install takes any of them": {want: 2, pages: []forgeapi.Release{{TagName: "v2.0.0", PublishedAt: young}, {TagName: "v0.9.1", PublishedAt: cutoff}}},
	} {
		read := 0
		gh := &fakeForge{t: t, releases: func(forgeapi.RepoRef) (forgeapi.Page[forgeapi.Release], error) {
			rel := tc.pages[min(read, len(tc.pages)-1)]
			rel.Assets = []forgeapi.Asset{{Name: "r-linux-" + runtime.GOARCH}}
			read++
			return forgeapi.Page[forgeapi.Release]{Items: []forgeapi.Release{rel}, Next: forgeapi.Cursor(fmt.Sprint(read))}, nil
		}}
		v := newVersionResolver(nil, forges{github: newForge(forgeapi.FamilyGitHub, gh, nil, slog.Default())}, nil, slog.Default())
		if _, err := v.offers(t.Context(), &offerQuery{source: "release:github/o/r", newest: "v2.0.0", row: tc.row, cutoff: cutoff}); err != nil || read != tc.want {
			t.Errorf("%s: %d pages, %v; want %d", name, read, err, tc.want)
		}
	}
}

// A release: source judges a release by the file an install would take.
func TestForgeOffers_LeavesOutAReleaseWithoutAFileForThisMachine(t *testing.T) {
	const repo = "api.github.com/repos/o/r/releases"
	v := fakeSources(t, map[string]string{repo: `[{"tag_name":"v2.0.0","published_at":"2027-01-05T00:00:00Z"},
		{"tag_name":"v1.9.0","published_at":"2027-01-01T00:00:00Z","assets":[{"name":"r-darwin-arm64.tar.gz"}]},
		{"tag_name":"v1.8.0","published_at":"2027-01-01T00:00:00Z","assets":[{"name":"r-linux-` + runtime.GOARCH + `.tar.gz"}]}]`})
	got, err := v.offers(t.Context(), &offerQuery{source: "release:github/o/r", newest: "v2.0.0", row: "v1.0.0"})
	if err != nil || len(got) != 2 || got[1].version != "v1.8.0" {
		t.Errorf("offers = %+v, %v; want v2.0.0 and v1.8.0", got, err)
	}
}

// TestOffers_ReadsEachSourcesOwnDates pins which clock counts for each source
// and what is left out: drafts, foreign prereleases, withdrawn versions.
func TestOffers_ReadsEachSourcesOwnDates(t *testing.T) {
	routes := map[string]string{
		"api.github.com/repos/o/r/releases": `[{"tag_name":"v3.0.0-rc.1","prerelease":true,"published_at":"2027-01-03T00:00:00Z","assets":[{"name":"r.gz"}]},{"tag_name":"nightly","prerelease":true,"published_at":"2027-01-03T00:00:00Z"},
			{"tag_name":"v2.5.0","prerelease":true,"published_at":"2027-01-03T00:00:00Z","assets":[{"name":"r.gz"}]},{"tag_name":"v9.0.0","draft":true},
			{"tag_name":"v2.0.0","created_at":"2020-01-01T00:00:00Z","published_at":"2027-01-02T00:00:00Z"}]`,
		"api.github.com/repos/o/old/releases":             `[{"tag_name":"v1.9.0","published_at":"2027-01-01T00:00:00Z","assets":[{"name":"r.gz"}]}]`,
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
	v := fakeSources(t, routes)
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
			got, err := v.offers(t.Context(), &offerQuery{source: tc.source, allowPre: pre, aq: tc.aq, newest: tc.newest, by: orderOf(tc.source, tc.aq)})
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
	if err := e.SetSettings(Settings{MinReleaseAgeDays: Count(days)}); err != nil {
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
	if ago := time.Since(before()); ago < day-partsWithin-time.Minute || ago > day-partsWithin+time.Minute {
		t.Errorf("npm may bring what is %s old, want the hours after 1.2.0 itself", ago)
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
		if err := e.SetSettings(Settings{MinReleaseAgeDays: Count(days)}); err == nil {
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
	row := &Tool{Source: "npm:x", Version: "1.0.0"}
	if d, err := v.Choose(ctx, row, nil, 3*day, offer{}); err == nil || d.take != "" {
		t.Errorf("Choose = %+v, %v; want an error alone", d, err)
	}
	if d := v.Cached(row, nil); d.take != "" {
		t.Errorf("Cached = %+v, want nothing offered", d)
	}
}

// Nothing is asked for a date where the answer cannot differ: a row at the
// newest version, and a setting of 0 days.
func TestChoose_AsksForNoDateInVain(t *testing.T) {
	v := fakeSources(t, map[string]string{"registry.npmjs.org/x/latest": `{"version":"2.0.0"}`, "registry.npmjs.org/x": "refused"})
	for version, age := range map[string]time.Duration{"2.0.0": 3 * day, "1.0.0": 0} {
		if d, err := v.Choose(t.Context(), &Tool{Source: "npm:x", Version: version}, nil, age, offer{}); err != nil || d.take != "2.0.0" {
			t.Errorf("a row at %s and a wait of %s: %+v, %v; want 2.0.0", version, age, d, err)
		}
	}
}

// Among several files of a release, the one that is installed says since when it
// waits.
func TestForgeOffers_TheInstalledFileCounts(t *testing.T) {
	const day2, day9 = "2027-01-02T00:00:00Z", "2027-01-09T00:00:00Z"
	file := func(name, at string) string {
		return fmt.Sprintf(`{"name":"%s-linux-%s","updated_at":%q}`, name, runtime.GOARCH, at)
	}
	v := fakeSources(t, map[string]string{"api.github.com/repos/o/r/releases": `[{"tag_name":"v2.0.0","published_at":"2027-01-01T00:00:00Z","assets":[` + file("server", day9) + "," + file("cli", day2) + `]}]`})
	for matching, want := range map[string]string{"cli": day2, "server": day9} {
		got, err := v.offers(t.Context(), &offerQuery{source: "release:github/o/r", newest: "v2.0.0", hints: &ReleaseHints{Matching: matching}})
		if err != nil || len(got) != 1 || got[0].out.Format(time.RFC3339) != want {
			t.Errorf("with the hint %q: %+v, %v; want out since %s", matching, got, err, want)
		}
	}
}

// A build named by its commit is held against the installed one by date, also
// when that one is older than the list.
func TestForgeOffers_KnowsTheInstalledBuildsDate(t *testing.T) {
	const repo = "api.github.com/repos/o/r/releases"
	build := func(tag, at string) string {
		return fmt.Sprintf(`{"tag_name":%q,"prerelease":true,"published_at":%q,"assets":[{"name":"r-linux-%s"}]}`, tag, at, runtime.GOARCH)
	}
	v := fakeSources(t, map[string]string{
		repo:                                  "[" + build("v2.0.0-0aaaaaa-nightly", "2027-01-05T00:00:00Z") + "," + build("v2.0.0-1bbbbbb-nightly", "2027-01-02T00:00:00Z") + "]",
		repo + "/tags/v2.0.0-fffffff-nightly": build("v2.0.0-fffffff-nightly", "2026-12-01T00:00:00Z"),
	})
	q := &offerQuery{source: "release:github/o/r", allowPre: true, newest: "v2.0.0-0aaaaaa-nightly", row: "v2.0.0-fffffff-nightly", cutoff: time.Date(2027, 1, 3, 0, 0, 0, 0, time.UTC)}
	offers, err := v.offers(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	d, err := choose(q.newest, q.row, q.by, offers, 3*day, offer{}, q.cutoff.Add(3*day))
	if err != nil || d.take != "v2.0.0-1bbbbbb-nightly" {
		t.Errorf("%+v, %v; want the build of 2 January", d, err)
	}
}

// TestDependencyCutoff pins the moment npm and uv get as their limit.
func TestDependencyCutoff(t *testing.T) {
	at := func(ago time.Duration) string { return time.Now().Add(-ago).UTC().Format(time.RFC3339) }
	routes := map[string]string{
		"registry.npmjs.org/x":    fmt.Sprintf(`{"versions":{"1.0.0":{},"1.1.0":{},"1.2.0":{},"1.3.0":{}},"time":{"1.0.0":%q,"1.1.0":%q,"1.2.0":%q}}`, at(90*day), at(day), at(time.Hour)),
		"registry.npmjs.org/busy": "refused",
		"pypi.org/pypi/x/json":    fmt.Sprintf(`{"info":{"version":"1.37.0"},"releases":{"1.37.0":[{"upload_time_iso_8601":%q}]}}`, at(day)),
	}
	e := newTestEngineClient(t, nil, nil, nil)
	e.versions = fakeSources(t, routes)
	if err := e.SetSettings(Settings{MinReleaseAgeDays: 3}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		source, version string
		ago             time.Duration // 0 for no limit
		fails           bool
	}{
		{source: "npm:x", version: "1.0.0", ago: 3 * day},
		{source: "npm:x", version: "1.1.0", ago: day - partsWithin},
		{source: "npm:x", version: "1.2.0"},
		{source: "npm:x", version: "1.3.0", ago: 3 * day},
		{source: "npm:x", version: "9.9.9", ago: 3 * day},
		{source: "npm:private", version: "1.0.0", ago: 3 * day},
		{source: "npm:busy", version: "1.0.0", fails: true},
		{source: "pip:x", version: "1.37", ago: day - partsWithin},
	} {
		got, err := e.dependencyCutoff(t.Context(), &Tool{Source: tc.source, Version: tc.version})
		if (err != nil) != tc.fails || got.IsZero() != (tc.ago == 0) {
			t.Errorf("%s %s: %s, %v; want %s ago", tc.source, tc.version, got, err, tc.ago)
			continue
		}
		if off := time.Since(got) - tc.ago; tc.ago != 0 && off.Abs() > time.Minute {
			t.Errorf("%s %s: %s ago, want %s", tc.source, tc.version, time.Since(got), tc.ago)
		}
	}
}

// uv gets the same limit as npm.
func TestInstallPip_BringsNothingYoungerAlong(t *testing.T) {
	argv := fakeUV(t)
	e := newTestEngineClient(t, nil, nil, nil)
	limit := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	e.inst.cutoff = func(context.Context) (time.Time, error) { return limit, nil }
	if _, err := e.inst.installPip(t.Context(), "x", &Tool{Version: "1.0.0"}, nil); err != nil {
		t.Fatal(err)
	}
	if calls := readArgv(t, argv); !strings.Contains(calls[0], " --exclude-newer=2027-01-02T03:04:05Z x==1.0.0") {
		t.Errorf("uv %q, want the limit before the package", calls)
	}
}

// taggedEngine has the tool x at v1.0.0, whose source is a repository's tags
// and so gives no date.
func taggedEngine(t *testing.T) *Engine {
	t.Helper()
	e := newTestEngineClient(t, &Catalog{
		Entries:  map[string]CatalogEntry{"x": {Name: "x", Source: "aqua:o/t", Aqua: &AquaPackage{VersionSource: "github_tag"}}},
		Backends: map[string]string{SourceAqua: ""},
	}, nil, nil)
	e.versions = fakeSources(t, map[string]string{"api.github.com/repos/o/t/tags": `[{"name":"v1.1.0"},{"name":"v1.0.0"}]`})
	if err := e.SetSettings(Settings{MinReleaseAgeDays: 3}); err != nil {
		t.Fatal(err)
	}
	seedManifest(t, e, map[string]Tool{"x": {Source: "aqua:o/t", Version: "v1.0.0"}})
	return e
}

// What was seen is kept in the state file, so a restart does not begin the wait
// anew, and the row follows the number of days as soon as it changes.
func TestUpdate_KeepsWhatItSaw(t *testing.T) {
	e := taggedEngine(t)
	runUpdate(t, e)
	st, err := e.store.State()
	if err != nil {
		t.Fatal(err)
	}
	if s := st.Tools["x"].Seen; s.Version != "v1.1.0" || s.Source != "aqua:o/t" || time.Since(s.Since) > time.Minute {
		t.Errorf("state = %+v, want v1.1.0 seen now", s)
	}
	if row := rowOf(t, e); row.WaitingVersion != "v1.1.0" || row.Latest != "" {
		t.Errorf("waiting %q, latest %q; want v1.1.0 waiting", row.WaitingVersion, row.Latest)
	}
	pin := func(on bool) {
		t.Helper()
		if _, err := e.Patch("x", PatchRequest{Pin: &on}); err != nil {
			t.Fatal(err)
		}
	}
	pin(true)
	if row := rowOf(t, e); row.WaitingVersion != "" {
		t.Errorf("a pinned row waits for %q, want nothing", row.WaitingVersion)
	}
	pin(false)
	if err := e.SetSettings(Settings{}); err != nil {
		t.Fatal(err)
	}
	if row := rowOf(t, e); row.WaitingVersion != "" || row.Latest != "v1.1.0" {
		t.Errorf("with 0 days: waiting %q, latest %q; want v1.1.0 offered", row.WaitingVersion, row.Latest)
	}
}

// What an update found without a wait says nothing about one with a wait.
func TestInventory_OffersNothingThatWasNotAskedWithTheWait(t *testing.T) {
	e := taggedEngine(t)
	if _, err := e.versions.Choose(t.Context(), &Tool{Source: "aqua:o/t", Version: "v1.0.0"}, e.aquaDef("aqua:o/t"), 0, offer{}); err != nil {
		t.Fatal(err)
	}
	if row := rowOf(t, e); row.Latest != "" || row.WaitingVersion != "" {
		t.Errorf("latest %q, waiting %q; want neither before the next update", row.Latest, row.WaitingVersion)
	}
}

// A version seen at one source has not waited at another.
func TestUpdateTarget_AnotherSourceStartsAnew(t *testing.T) {
	e := taggedEngine(t)
	for source, want := range map[string]string{"aqua:o/t": "v1.1.0", "aqua:o/before": "v1.0.0"} {
		if err := e.store.MutateState(func(s *State) {
			s.Tools["x"] = ToolStatus{Seen: SeenVersion{Version: "v1.1.0", Since: time.Now().Add(-9 * day), Source: source}}
		}); err != nil {
			t.Fatal(err)
		}
		d, err := e.updateTarget(t.Context(), "x", &Tool{Source: "aqua:o/t", Version: "v1.0.0"}, 3*day)
		if err != nil || d.take != want {
			t.Errorf("seen at %s: %+v, %v; want %s", source, d, err, want)
		}
	}
}

func TestFirstVersion_SaysThatNobodyKnowsItsAge(t *testing.T) {
	e := taggedEngine(t)
	logs := captureLogs(e)
	got, err := e.firstVersion(t.Context(), "x", &Tool{Source: "aqua:o/t"})
	if err != nil || got != "v1.1.0" {
		t.Fatalf("firstVersion = %q, %v; want v1.1.0", got, err)
	}
	if !logs.has("does not say since when it is out") {
		t.Errorf("logs = %q, want the unknown age told", logs.all())
	}
}

func TestSeed_CarriesTheNumberOfDays(t *testing.T) {
	e := newTestEngineClient(t, nil, nil, &Manifest{MinReleaseAgeDays: 7})
	if got, err := e.Settings(); err != nil || got.MinReleaseAgeDays != 7 {
		t.Errorf("Settings = %+v, %v; want the seed's 7 days", got, err)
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

// A version whose release its maker took back, in a repository with more tags than are
// read, is not listed any more. Else each update would fail on it, for good.
func TestStillTagged_ATakenBackReleaseOfARepositoryWithTooManyTags(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/tags") {
			fmt.Fprint(w, fullPage("name", "v1.0.0"))
			return
		}
		http.NotFound(w, r)
	}))
	v := newTestVersionResolver(srv.Client())
	there, err := v.stillTagged(t.Context(), "owner/repo", &offerQuery{aq: &AquaPackage{Type: aquaTypeHTTP}}, "v2.0.0")
	if there || err != nil {
		t.Errorf("stillTagged of a version taken back = %v, %v, want false", there, err)
	}
	if _, err = v.stillTagged(t.Context(), "owner/repo", &offerQuery{aq: &AquaPackage{Type: aquaTypeGitHubRelease, VersionSource: "github_tag"}}, "v2.0.0"); !errors.Is(err, errListPastCap) {
		t.Errorf("stillTagged of a tag alone = %v, want that the list could not be read whole", err)
	}
}
