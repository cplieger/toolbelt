package toolbelt

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Each source answers the maker's newest release without the switch and the
// highest version with it, a withdrawn or unpublished one left out.
func TestLatest_PrereleasesBySource(t *testing.T) {
	routes := map[string]string{
		"api.github.com/repos/o/r/releases/latest":      `{"tag_name":"v2.0.0"}`,
		"api.github.com/repos/o/r/releases":             `[{"tag_name":"v4.0.0-rc.1","draft":true,"prerelease":true},{"tag_name":"nightly","prerelease":true},{"tag_name":"v3.0.0-rc.2","prerelease":true},{"tag_name":"v3.0.0-rc.1","prerelease":true},{"tag_name":"v2.0.0"}]`,
		"registry.npmjs.org/@o%2Fx/latest":              `{"version":"2.0.0"}`,
		"registry.npmjs.org/-/package/@o%2Fx/dist-tags": `{"latest":"2.0.0","old":"1.9.0","beta":"3.0.0-beta.1","next":"3.0.0-rc.1"}`,
		"pypi.org/pypi/x/json":                          `{"info":{"version":"2.0.0"},"releases":{"2.0.0":[{"yanked":false}],"3.0.0rc1":[{"yanked":true},{"yanked":false}],"3.0.0rc2":[{"yanked":true}],"4.0.0a1":[]}}`,
		"pypi.org/pypi/nightly/json":                    `{"info":{"version":"2.0.0"},"releases":{"3.0.0.dev1":[{}],"3.0.0.dev2":[{}],"2.0.0":[{}]}}`,
		"pypi.org/pypi/post/json":                       `{"info":{"version":"2.0.0.post1"},"releases":{"2.0.0":[{}],"2.0.0rc1":[{}],"2.0.0.post1":[{}]}}`,
		"crates.io/api/v1/crates/x":                     `{"crate":{"max_version":"3.0.0-rc.1","max_stable_version":"2.0.0","newest_version":"1.9.9"}}`,
		"go.dev/dl/?mode=json":                          `[{"version":"go2.0.0"}]`,
		"go.dev/dl/?mode=json&include=all":              `[{"version":"go2.0.0"},{"version":"go3.0rc1"}]`,
		"registry.npmjs.org/ahead/latest":               `{"version":"2.0.0"}`,
		"registry.npmjs.org/-/package/ahead/dist-tags":  `{"latest":"2.0.0","beta":"2.0.0-beta.4"}`,
	}
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		at := r.Host + r.URL.EscapedPath()
		if r.Host == "go.dev" {
			at += "?" + r.URL.RawQuery
		}
		body, ok := routes[at]
		if !ok {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, body)
	}))
	for _, tc := range []struct {
		source, pre string
		aq          *AquaPackage
		stable      string
	}{
		{source: "release:github/o/r", stable: "v2.0.0", pre: "v3.0.0-rc.2"},
		{source: "aqua:o/r", aq: &AquaPackage{Type: aquaTypeGitHubRelease}, stable: "v2.0.0", pre: "v3.0.0-rc.2"},
		{source: "aqua:o/r", aq: &AquaPackage{Type: aquaTypeGitHubRelease, VersionFilter: `not (Version endsWith "rc.2")`}, stable: "v2.0.0", pre: "v3.0.0-rc.1"},
		{source: "npm:@o/x", stable: "2.0.0", pre: "3.0.0-rc.1"},
		{source: "npm:ahead", stable: "2.0.0", pre: "2.0.0"},
		{source: "pip:x", stable: "2.0.0", pre: "3.0.0rc1"},
		{source: "pip:nightly", stable: "2.0.0", pre: "3.0.0.dev2"},
		{source: "pip:post", stable: "2.0.0.post1", pre: "2.0.0.post1"},
		{source: "cargo:x", stable: "2.0.0", pre: "3.0.0-rc.1"},
		{source: "aqua:golang/go", aq: &AquaPackage{Type: aquaTypeHTTP}, stable: "go2.0.0", pre: "go3.0rc1"},
	} {
		for with, want := range map[bool]string{false: tc.stable, true: tc.pre} {
			got, err := newTestVersionResolver(srv.Client()).Latest(t.Context(), &Tool{Source: tc.source, Version: "1.0.0", Prereleases: with}, tc.aq)
			if err != nil || got != want {
				t.Errorf("%s, prereleases %v: Latest = %q, %v; want %q", tc.source, with, got, err, want)
			}
		}
	}
}

// GitHub answers 404 for the latest release of a repository that has published
// prereleases alone, as for one that is not there.
func TestLatest_AGitHubRepositoryWithPrereleasesAlone(t *testing.T) {
	releases := `[{"tag_name":"v1.0.0-rc.1","prerelease":true}]`
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/releases" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, releases)
	}))
	for source, only := range map[string]bool{"release:github/o/r": true, "release:github/o/gone": false} {
		_, err := newTestVersionResolver(srv.Client()).Latest(t.Context(), &Tool{Source: source}, nil)
		if err == nil || errors.Is(err, errOnlyPrereleases) != only {
			t.Errorf("%s: Latest = %v, want an error that names prereleases: %v", source, err, only)
		}
	}
	releases = `[{"tag_name":"v1.0.0-rc.1","prerelease":true,"draft":true}]`
	if _, err := newTestVersionResolver(srv.Client()).Latest(t.Context(), &Tool{Source: "release:github/o/r"}, nil); errors.Is(err, errOnlyPrereleases) {
		t.Errorf("an unpublished prerelease: Latest = %v, want no word of prereleases", err)
	}
}

// TestUpdate_LeavesThePrereleaseWithoutTheSwitch pins both ways of the switch
// on an installed prerelease, and that it alone starts no job.
func TestUpdate_LeavesThePrereleaseWithoutTheSwitch(t *testing.T) {
	tool := func(version string) string { return "#!/bin/sh\necho tool " + version }
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch p := r.URL.Path; {
		case strings.HasSuffix(p, "/releases/latest"):
			fmt.Fprint(w, `{"tag_name":"v1.0.0"}`)
		case strings.HasSuffix(p, "/releases"):
			fmt.Fprint(w, `[{"tag_name":"v2.0.0-rc.2","prerelease":true},{"tag_name":"v1.0.0"}]`)
		default:
			fmt.Fprint(w, tool(strings.TrimSuffix(p[strings.LastIndex(p, "_")+1:], ".raw")))
		}
	}))
	cat := &Catalog{Entries: map[string]CatalogEntry{"tool": {
		Name: "tool", Source: "aqua:o/tool", VersionArgs: []string{"--version"},
		Aqua: &AquaPackage{
			Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "tool",
			Asset: "tool_{{trimV .Version}}.raw", Format: formatRaw, Files: []AquaFile{{Name: "tool"}},
		},
	}}}
	e := newTestEngineClient(t, cat, srv.Client(), nil)
	addFixtureTool(t, e, "tool", "v2.0.0-rc.1", false)
	update := func(want string) {
		t.Helper()
		job, err := e.Update()
		if err != nil {
			t.Fatal(err)
		}
		if final, got := waitJob(t, e, job.ID), rowOf(t, e); final.State != JobDone || got.InstalledVersion != want {
			t.Errorf("update = %s %s, installed %s; want %s", final.State, final.Error, got.InstalledVersion, want)
		}
	}
	update("v1.0.0")
	on := true
	if job, err := e.Patch("tool", PatchRequest{Prereleases: &on}); err != nil || job != nil {
		t.Fatalf("Patch = %v, %v; want no job", job, err)
	}
	if !rowOf(t, e).Prereleases {
		t.Error("the row does not say that it takes prereleases")
	}
	update("v2.0.0-rc.2")
}

// A maker who has published prereleases alone leaves an installed one where it
// is; the job says why and does not fail.
func TestUpdate_KeepsAToolThatHasPrereleasesAlone(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `[{"tag_name":"v2.0.0-rc.1"}]`)
	}))
	e := newTestEngineClient(t, nil, srv.Client(), nil)
	seedManifest(t, e, map[string]Tool{"tool": {Source: "release:gitlab/o/tool", Version: "v2.0.0-beta.1"}})
	job, err := e.Update()
	if err != nil {
		t.Fatal(err)
	}
	final := waitJob(t, e, job.ID)
	if out := strings.Join(final.OutputTail, "\n"); final.State != JobDone || !strings.Contains(out, "tool stays at v2.0.0-beta.1") || !strings.Contains(out, "set prereleases on the tool") {
		t.Errorf("update = %s %s, output %q; want it done with the reason", final.State, final.Error, out)
	}
	if got := rowOf(t, e).Version; got != "v2.0.0-beta.1" {
		t.Errorf("version = %s, want the installed one", got)
	}
}

func TestPrereleases_RefusedWhereTheEngineChoosesNoVersion(t *testing.T) {
	e := newTestEngine(t, nil)
	if _, err := e.Add(t.Context(), &AddRequest{Name: "x", Source: SourceManual, Version: "1", Install: "true", Prereleases: true}); err == nil || !strings.Contains(err.Error(), "prereleases") {
		t.Errorf("Add = %v, want it refused", err)
	}
	seedManifest(t, e, map[string]Tool{"jq": {Source: "apt:jq", Version: "1.7", Disabled: true}})
	on := true
	if _, err := e.Patch("jq", PatchRequest{Prereleases: &on}); err == nil || !strings.Contains(err.Error(), "prereleases") {
		t.Errorf("Patch = %v, want it refused", err)
	}
}
