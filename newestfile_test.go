package toolbelt

import (
	"strings"
	"testing"
)

// lycheeverse/lychee v0.25.0 came out without its musl build, which the release
// before it has. Its maker's own "latest" stays v0.25.0.
func TestChoose_ANewestReleaseWithoutTheFile(t *testing.T) {
	const (
		latest   = "api.github.com/repos/o/t/releases/latest"
		releases = "api.github.com/repos/o/t/releases"
		wrong    = `{"tag_name":"v0.25.0","assets":[{"name":"t-windows.zip"}]}`
		right    = `{"tag_name":"v0.24.2","assets":[{"name":"t-linux.tar.gz"}]}`
		older    = `{"tag_name":"v0.24.1","assets":[{"name":"t-linux.tar.gz"}]}`
		higher   = `{"tag_name":"v0.26.0","assets":[{"name":"t-linux.tar.gz"}]}`
		rc       = `{"tag_name":"v0.26.0-rc.1","prerelease":true,"assets":[{"name":"t-linux.tar.gz"}]}`
		file     = "t-linux.tar.gz"
	)
	aq := &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "t", Asset: file}
	mine := &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "t", Asset: file, VersionFilter: `Version startsWith "v"`}
	// sqlc-dev/sqlc and anthropics/claude-code: the newest versions come from another
	// place than the definition's type says.
	elsewhere := &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "t", Asset: file, VersionConstr: "false",
		VersionOverrides: []AquaVersionOverride{{VersionConstr: "true", Type: aquaTypeHTTP, URL: new("https://downloads.example.com/" + file)}}}
	moved := &AquaPackage{Type: aquaTypeHTTP, RepoOwner: "o", RepoName: "t", URL: "https://downloads.example.com/" + file, VersionConstr: "false",
		VersionOverrides: []AquaVersionOverride{{VersionConstr: "true", Type: aquaTypeGitHubRelease, Asset: new(file)}}}
	cli := &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "t", Asset: file, VersionPrefix: "cli-"}
	list := func(rels ...string) string { return "[" + strings.Join(rels, ",") + "]" }
	for name, tc := range map[string]struct {
		routes  map[string]string
		source  string
		aq      *AquaPackage
		version string
		pre     bool
		want    string
		passed  passedOver
	}{
		"the one before":            {map[string]string{latest: wrong, releases: list(wrong, older, right)}, "aqua:o/t", aq, "", false, "v0.24.2", passedOver{"v0.25.0", file}},
		"nobody has it":             {map[string]string{latest: wrong, releases: list(wrong)}, "aqua:o/t", aq, "", false, "v0.25.0", passedOver{}},
		"above the maker's word":    {map[string]string{latest: wrong, releases: list(higher, wrong, right)}, "aqua:o/t", aq, "", false, "v0.24.2", passedOver{"v0.25.0", file}},
		"no list to look at":        {map[string]string{latest: wrong, releases: "broken"}, "aqua:o/t", aq, "", false, "", passedOver{}},
		"on the one without":        {map[string]string{latest: wrong, releases: list(wrong, right)}, "aqua:o/t", aq, "v0.25.0", false, "v0.24.2", passedOver{"v0.25.0", file}},
		"on one that lost it":       {map[string]string{latest: wrong, releases: list(wrong, right)}, "aqua:o/t", aq, "v0.24.9", false, "v0.24.9", passedOver{"v0.25.0", file}},
		"a prerelease above":        {map[string]string{latest: wrong, releases: list(rc, wrong, right)}, "aqua:o/t", aq, "", true, "v0.26.0-rc.1", passedOver{}},
		"another product's":         {map[string]string{latest: `{"tag_name":"lib-v9.0.0"}`, releases: list(`{"tag_name":"lib-v9.0.0"}`, wrong, right)}, "aqua:o/t", mine, "", false, "v0.24.2", passedOver{"v0.25.0", file}},
		"on a -stable without it":   {map[string]string{latest: `{"tag_name":"4.7.2-stable","assets":[]}`, releases: list(`{"tag_name":"4.8.0-rc.1","prerelease":true,"assets":[{"name":"t-linux.tar.gz"}]}`, `{"tag_name":"4.7.1-stable","assets":[{"name":"t-linux.tar.gz"}]}`)}, "aqua:o/t", aq, "4.7.2-stable", false, "4.7.1-stable", passedOver{"4.7.2-stable", file}},
		"on a tag without a number": {map[string]string{latest: wrong, releases: list(wrong, right)}, "aqua:o/t", aq, "rolling", false, "rolling", passedOver{"v0.25.0", file}},
		"uploaded meanwhile":        {map[string]string{latest: wrong, releases: list(`{"tag_name":"v0.25.0","assets":[{"name":"t-linux.tar.gz"}]}`, right)}, "aqua:o/t", aq, "", false, "v0.24.2", passedOver{"v0.25.0", file}},
		"on a prerelease of it":     {map[string]string{latest: wrong, releases: list(wrong, right)}, "aqua:o/t", aq, "v0.25.0-rc.1", false, "v0.25.0-rc.1", passedOver{"v0.25.0", file}},
		"on one above it":           {map[string]string{latest: wrong, releases: list(wrong, right)}, "aqua:o/t", aq, "v0.25.1", false, "v0.25.1", passedOver{"v0.25.0", file}},
		"a tag without a number":    {map[string]string{latest: `{"tag_name":"stable","assets":[]}`, releases: list(right)}, "aqua:o/t", aq, "", false, "v0.24.2", passedOver{"stable", file}},
		"its file is elsewhere":     {map[string]string{latest: wrong, releases: list(wrong, right)}, "aqua:o/t", elsewhere, "", false, "v0.25.0", passedOver{}},
		"its file came to GitHub":   {map[string]string{latest: wrong, releases: list(wrong, right)}, "aqua:o/t", moved, "", false, "v0.24.2", passedOver{"v0.25.0", file}},
		"another product's alpha":   {map[string]string{latest: `{"tag_name":"driver-v3.0.0-alpha.2"}`, releases: list(`{"tag_name":"cli-v3.0.0-alpha.2","assets":[{"name":"t-linux.tar.gz"}]}`, `{"tag_name":"cli-v2.0.0","assets":[{"name":"t-linux.tar.gz"}]}`)}, "aqua:o/t", cli, "", false, "cli-v2.0.0", passedOver{}},
		"finished as -stable":       {map[string]string{latest: `{"tag_name":"4.7.2-stable","assets":[]}`, releases: list(`{"tag_name":"4.7.2-stable","assets":[]}`, `{"tag_name":"4.7.1-stable","assets":[{"name":"t-linux.tar.gz"}]}`)}, "aqua:o/t", aq, "", false, "4.7.1-stable", passedOver{"4.7.2-stable", file}},
	} {
		t.Run(name, func(t *testing.T) {
			tool := &Tool{Source: tc.source, Version: tc.version}
			if tc.pre {
				tool.Prereleases = new(true)
			}
			got, err := fakeSources(t, tc.routes).Choose(t.Context(), tool, tc.aq, 0, offer{})
			if (err != nil) != (tc.want == "") || got.take != tc.want || got.passed != tc.passed {
				t.Errorf("Choose = %q, passed over %+v, %v; want %q, passed over %+v", got.take, got.passed, err, tc.want, tc.passed)
			}
		})
	}
}

// An older version in place of the newest is never taken in silence.
func TestUpdate_TellsWhatItPassedOver(t *testing.T) {
	e := newTestEngineClient(t, &Catalog{
		Entries:  map[string]CatalogEntry{"x": {Name: "x", Source: "aqua:o/t", Aqua: &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "t", Asset: "t.tar.gz"}}},
		Backends: map[string]string{SourceAqua: ""},
	}, nil, nil)
	const bare = `{"tag_name":"v2.0.0","assets":[]}`
	e.versions = fakeSources(t, map[string]string{
		"api.github.com/repos/o/t/releases/latest": bare,
		"api.github.com/repos/o/t/releases":        `[` + bare + `,{"tag_name":"v1.0.0","assets":[{"name":"t.tar.gz"}]}]`,
	})
	logs := captureLogs(e)
	e.versions.log = e.log
	seedManifest(t, e, map[string]Tool{"x": {Source: "aqua:o/t", Version: "v1.0.0"}})
	job := runUpdate(t, e)
	if out := strings.Join(job.OutputTail, "\n"); !strings.Contains(out, "x: v2.0.0 has no file t.tar.gz") {
		t.Errorf("output = %q, want v2.0.0 and its missing file named", out)
	}
	if !logs.has("tools.version.file_missing") {
		t.Errorf("logs = %q, want the release without the file told", logs.all())
	}
	if row := rowOf(t, e); row.IncompleteVersion != "v2.0.0" || row.Latest != "" {
		t.Errorf("incomplete %q, latest %q; want v2.0.0 named and nothing to update to", row.IncompleteVersion, row.Latest)
	}
	if err := e.SetSettings(Settings{MinReleaseAgeDays: 7}); err != nil {
		t.Fatal(err)
	}
	if row := rowOf(t, e); row.IncompleteVersion != "v2.0.0" {
		t.Errorf("incomplete %q with a wait set since, want v2.0.0 still named", row.IncompleteVersion)
	}
	if _, err := e.Patch("x", PatchRequest{Pin: new(true)}); err != nil {
		t.Fatal(err)
	}
	if row := rowOf(t, e); row.IncompleteVersion != "" {
		t.Errorf("a pinned row names %q, want nothing", row.IncompleteVersion)
	}
}

// The row names what was passed over from its first installation on.
func TestChoose_AFirstVersionIsRememberedForItsRow(t *testing.T) {
	const bare, full = `{"tag_name":"v2.0.0","assets":[]}`, `{"tag_name":"v1.0.0","assets":[{"name":"t.tar.gz"}]}`
	v := fakeSources(t, map[string]string{"api.github.com/repos/o/t/releases/latest": bare, "api.github.com/repos/o/t/releases": `[` + bare + `,` + full + `]`})
	aq := &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "t", Asset: "t.tar.gz"}
	if _, err := v.Choose(t.Context(), &Tool{Source: "aqua:o/t"}, aq, 0, offer{}); err != nil {
		t.Fatal(err)
	}
	if got := v.Cached(&Tool{Source: "aqua:o/t", Version: "v1.0.0"}, aq); got.passed.version != "v2.0.0" {
		t.Errorf("Cached for the installed row = %+v, want v2.0.0 passed over", got)
	}
}
