package toolbelt

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/forgeapi/v3"
)

// Each source answers the maker's newest release without the switch and the
// highest version with it, a withdrawn or unpublished one left out, and never
// less with it than without it.
func TestLatest_PrereleasesBySource(t *testing.T) {
	routes := map[string]string{
		"api.github.com/repos/o/r/releases/latest": `{"tag_name":"v2.0.0"}`,
		"api.github.com/repos/o/r/releases": `[{"tag_name":"v4.0.0-rc.1","draft":true,"prerelease":true,"assets":[{"name":"r_v4.0.0-rc.1.gz"}]},
			{"tag_name":"nightly","prerelease":true},{"tag_name":"nightly-6435f852","prerelease":true,"assets":[{"name":"r_nightly-6435f852.gz"}]},
			{"tag_name":"envtest-v5.0.0-rc.1","prerelease":true,"assets":[{"name":"r_envtest-v5.0.0-rc.1.gz"}]},
			{"tag_name":"v3.1.0-rc.1","prerelease":true,"assets":[{"name":"other.gz"}]},
			{"tag_name":"v3.0.0-rc10","prerelease":true,"assets":[{"name":"r_v3.0.0-rc10.gz"}]},
			{"tag_name":"v3.0.0-rc9","prerelease":true,"assets":[{"name":"r_v3.0.0-rc9.gz"}]},{"tag_name":"v2.0.0"}]`,
		"api.github.com/repos/o/marked/releases/latest": `{"tag_name":"v2.0.0"}`,
		"api.github.com/repos/o/marked/releases":        `[{"tag_name":"4.0.0-rc.1","prerelease":true},{"tag_name":"3.0.0","prerelease":true,"assets":[{"name":"r"}]},{"tag_name":"v2.0.0"}]`,
		"api.github.com/repos/o/k3s/tags":               `[{"name":"v1.31.0-rc1+k3s1"},{"name":"v1.30.0+k3s1"},{"name":"v1.32.0-rc1"}]`,
		"registry.npmjs.org/astray/latest":              `{"version":"3.0.0-beta.1"}`,
		"registry.npmjs.org/-/package/astray/dist-tags": `{"latest":"3.0.0-beta.1","v2":"2.0.0"}`,
		"pypi.org/pypi/epoch/json":                      `{"info":{"version":"1!1.0"},"releases":{"99.0":[{}],"1!1.0":[{}]}}`,
		"api.github.com/repos/o/plain/releases/latest":  `{"tag_name":"v2.0.0"}`,
		"api.github.com/repos/o/plain/releases":         `[{"tag_name":"v2.0.0"},{"tag_name":"v2.0.0-rc.1","prerelease":true},{"tag_name":"v1.0.0"}]`,
		"api.github.com/repos/o/builds/releases/latest": `{"tag_name":"v2.0.0"}`,
		"api.github.com/repos/o/builds/releases":        `[{"tag_name":"v2.1.0-fffffff-nightly","prerelease":true,"published_at":"2027-01-01T00:00:00Z","assets":[{"name":"r"}]},{"tag_name":"v2.1.0-0aaaaaa-nightly","prerelease":true,"published_at":"2027-01-02T00:00:00Z","assets":[{"name":"r"}]}]`,
		"api.github.com/repos/o/tags/releases/latest":   `{"tag_name":"latest"}`,
		"api.github.com/repos/o/tags/releases":          `[{"tag_name":"latest"}]`,
		"api.github.com/repos/o/tags/tags":              `[{"name":"v2.0.0"},{"name":"v3.0.0-rc.1"}]`,
		"api.github.com/repos/o/listed/tags":            `[{"name":"v2.0.0"},{"name":"v3.0.0-beta9"},{"name":"v3.0.0-beta10"}]`,
		"registry.npmjs.org/@o%2Fx/latest":              `{"version":"2.0.0"}`,
		"registry.npmjs.org/-/package/@o%2Fx/dist-tags": `{"latest":"2.0.0","old":"1.9.0","beta":"3.0.0-beta.1","next":"3.0.0-rc.1"}`,
		"registry.npmjs.org/ahead/latest":               `{"version":"2.0.0"}`,
		"registry.npmjs.org/-/package/ahead/dist-tags":  `{"latest":"2.0.0","beta":"2.0.0-beta.4"}`,
		"pypi.org/pypi/x/json":                          `{"info":{"version":"2.0.0"},"releases":{"2.0.0":[{"yanked":false}],"3.0.0rc1":[{"yanked":true},{"yanked":false}],"3.0.0rc2":[{"yanked":true}],"4.0.0a1":[]}}`,
		"pypi.org/pypi/counted/json":                    `{"info":{"version":"1.4.0"},"releases":{"2.0.0b25":[{}],"2.0.0b9":[{}],"2.0.0a49":[{}],"2.0.0.dev99":[{}],"1.4.0":[{}]}}`,
		"pypi.org/pypi/nightly/json":                    `{"info":{"version":"2.0.0"},"releases":{"3.0.0.dev9":[{}],"3.0.0.dev10":[{}],"2.0.0":[{}]}}`,
		"pypi.org/pypi/post/json":                       `{"info":{"version":"2.0.0.post1"},"releases":{"2.0.0":[{"yanked":true}],"2.0.0rc1":[{}],"2.0.0.post1":[{}]}}`,
		"crates.io/api/v1/crates/x":                     `{"crate":{"max_version":"3.0.0-rc.1","max_stable_version":"2.0.0","newest_version":"1.9.9"}}`,
		"go.dev/dl/?mode=json":                          `[{"version":"go1.27.5"}]`,
		"go.dev/dl/?mode=json&include=all":              `[{"version":"go1.27.5"},{"version":"go1.28rc2"},{"version":"go1.28rc10"}]`,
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
	release := func(filter string) *AquaPackage {
		return &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r_{{.Version}}.gz", Format: "gz", Files: []AquaFile{{Name: "r"}}, VersionFilter: filter}
	}
	const releasesAlone = `Version startsWith "go" and not (Version contains "rc" or Version contains "beta")`
	for _, tc := range []struct {
		aq          *AquaPackage
		source      string
		stable, pre string
	}{
		{source: "release:github/o/r", stable: "v2.0.0", pre: "v3.1.0-rc.1"},
		{source: "aqua:o/r", aq: release(""), stable: "v2.0.0", pre: "v3.0.0-rc10"},
		{source: "aqua:o/r", aq: release(`not (Version contains "rc")`), stable: "v2.0.0", pre: "v3.0.0-rc10"},
		{source: "release:github/o/plain", stable: "v2.0.0", pre: "v2.0.0"},
		{source: "release:github/o/builds", stable: "v2.0.0", pre: "v2.1.0-0aaaaaa-nightly"},
		{source: "aqua:o/tags", aq: &AquaPackage{Type: aquaTypeGitHubRelease, VersionFilter: `Version startsWith "v"`}, stable: "v2.0.0", pre: "v2.0.0"},
		{source: "aqua:o/listed", aq: &AquaPackage{VersionSource: "github_tag"}, stable: "v2.0.0", pre: "v3.0.0-beta10"},
		{source: "release:github/o/marked", stable: "v2.0.0", pre: "3.0.0"},
		{source: "aqua:o/k3s", aq: &AquaPackage{VersionSource: "github_tag", VersionFilter: `Version matches "^v[0-9.]+\\+k3s"`}, stable: "v1.30.0+k3s1", pre: "v1.31.0-rc1+k3s1"},
		{source: "npm:astray", stable: "2.0.0", pre: "3.0.0-beta.1"},
		{source: "pip:epoch", stable: "1!1.0", pre: "1!1.0"},
		{source: "npm:@o/x", stable: "2.0.0", pre: "3.0.0-rc.1"},
		{source: "npm:ahead", stable: "2.0.0", pre: "2.0.0"},
		{source: "pip:x", stable: "2.0.0", pre: "3.0.0rc1"},
		{source: "pip:counted", stable: "1.4.0", pre: "2.0.0b25"},
		{source: "pip:nightly", stable: "2.0.0", pre: "3.0.0.dev10"},
		{source: "pip:post", stable: "2.0.0.post1", pre: "2.0.0.post1"},
		{source: "cargo:x", stable: "2.0.0", pre: "3.0.0-rc.1"},
		{source: "aqua:golang/go", aq: &AquaPackage{Type: aquaTypeHTTP, VersionFilter: releasesAlone}, stable: "go1.27.5", pre: "go1.28rc10"},
	} {
		for with, want := range map[bool]string{false: tc.stable, true: tc.pre} {
			got, err := newTestVersionResolver(srv.Client()).Latest(t.Context(), &Tool{Source: tc.source, Version: "1.0.0", Prereleases: new(with)}, tc.aq)
			if err != nil || got != want {
				t.Errorf("%s, prereleases %v: Latest = %q, %v; want %q", tc.source, with, got, err, want)
			}
		}
	}
}

// A maker who has published prereleases alone: a tool begins with one and goes
// on, at every source, unless the switch says no or it is on a release.
func TestLatest_AMakerWithPrereleasesAlone(t *testing.T) {
	routes := map[string]string{
		"api.github.com/repos/o/r/releases":        `[{"tag_name":"v1.0.0-rc.1","prerelease":true,"assets":[{"name":"r"}]}]`,
		"api.github.com/repos/o/nightly/releases":  `[{"tag_name":"nightly","prerelease":true}]`,
		"registry.npmjs.org/x/latest":              `{"version":"1.0.0-beta.3"}`,
		"registry.npmjs.org/-/package/x/dist-tags": `{"latest":"1.0.0-beta.3","placeholder":"0.0.0-placeholder"}`,
		"pypi.org/pypi/x/json":                     `{"info":{"version":"1.0.0.dev3"},"releases":{"1.0.0.dev3":[{}]}}`,
		"crates.io/api/v1/crates/x":                `{"crate":{"max_version":"1.0.0-beta.3","max_stable_version":null,"newest_version":"1.0.0-beta.3"}}`,
	}
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := routes[r.Host+r.URL.EscapedPath()]
		if !ok {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, body)
	}))
	for source, want := range map[string]string{"release:github/o/r": "v1.0.0-rc.1", "npm:x": "1.0.0-beta.3", "pip:x": "1.0.0.dev3", "cargo:x": "1.0.0-beta.3"} {
		v := newTestVersionResolver(srv.Client())
		for name, tool := range map[string]*Tool{"new, switched off": {Source: source, Prereleases: new(false)}, "on a release": {Source: source, Version: "0.9.0"}} {
			if got, err := v.Choose(t.Context(), tool, nil, 0, offer{}); !errors.Is(err, errOnlyPrereleases) {
				t.Errorf("%s %s: Choose = %q, %v; want errOnlyPrereleases", source, name, got.take, err)
			}
		}
		for name, tool := range map[string]*Tool{"new": {Source: source}, "with the switch": {Source: source, Prereleases: new(true)}, "on a prerelease": {Source: source, Version: "0.9.0-beta.1"}} {
			if got, err := v.Choose(t.Context(), tool, nil, 0, offer{}); err != nil || got.take != want || !got.pre {
				t.Errorf("%s %s: Choose = %q, prereleases %v, %v; want %q", source, name, got.take, got.pre, err, want)
			}
		}
		if got := v.Cached(&Tool{Source: source, Version: "0.9.0"}, nil); got.take != "" {
			t.Errorf("%s: a tool on a release is offered %q", source, got.take)
		}
	}
	if got, err := newTestVersionResolver(srv.Client()).Latest(t.Context(), &Tool{Source: "release:github/o/nightly", Prereleases: new(true)}, nil); !errors.Is(err, errNoNumbered) {
		t.Errorf("a rolling tag alone: Latest = %q, %v; want errNoNumbered", got, err)
	}
}

// Without the switch a tool takes what its maker calls the newest, and a higher
// prerelease only when it is above that already.
func TestLatest_WhatTheMakerCallsTheNewestComesFirst(t *testing.T) {
	const latest, tags = "registry.npmjs.org/x/latest", "registry.npmjs.org/-/package/x/dist-tags"
	beta := map[string]string{latest: `{"version":"1.0.0-beta.4"}`, tags: `{"latest":"1.0.0-beta.4","nightly":"1.0.0-nightly.77","old":"1.1.0-beta","next":"1.1.0-beta-2"}`}
	done := map[string]string{latest: `{"version":"1.0.0"}`, tags: `{"latest":"1.0.0","nightly":"1.1.0-nightly.5","linux":"1.1.0-nightly.5-linux-x64"}`}
	marked := func(newest string) map[string]string {
		return map[string]string{
			"api.github.com/repos/o/r/releases/latest": `{"tag_name":"` + newest + `"}`,
			"api.github.com/repos/o/r/releases":        `[{"tag_name":"4.8-dev3","prerelease":true,"assets":[{"name":"r"}]},{"tag_name":"` + newest + `"}]`,
		}
	}
	for name, tc := range map[string]struct {
		routes          map[string]string
		source, on, get string
	}{
		"a first version":                               {beta, "npm:x", "", "1.0.0-beta.4"},
		"below a maker's newest prerelease":             {beta, "npm:x", "1.0.0-beta.3", "1.0.0-beta.4"},
		"above it":                                      {beta, "npm:x", "1.1.0-beta", "1.1.0-beta-2"},
		"below the finished version":                    {done, "npm:x", "1.0.0-beta.4", "1.0.0"},
		"above it, past the builds for one system":      {done, "npm:x", "1.1.0-beta.1", "1.1.0-nightly.5"},
		"above it at a maker who marks finished ones":   {marked("4.7.2-stable"), "release:github/o/r", "4.8-dev3", "4.8-dev3"},
		"on a finished one that is marked":              {marked("4.7.2-stable"), "release:github/o/r", "4.7.1-stable", "4.7.2-stable"},
		"on the last one that is marked":                {marked("4.7.2"), "release:github/o/r", "4.7.1-stable", "4.7.2"},
		"on the newest finished one, which is a marked": {marked("4.7.2-stable"), "release:github/o/r", "4.7.2-stable", "4.7.2-stable"},
	} {
		if got, err := fakeSources(t, tc.routes).Latest(t.Context(), &Tool{Source: tc.source, Version: tc.on}, nil); err != nil || got != tc.get {
			t.Errorf("%s: Latest = %q, %v; want %q", name, got, err, tc.get)
		}
	}
	if got, err := fakeSources(t, beta).Latest(t.Context(), &Tool{Source: "npm:x", Prereleases: new(true)}, nil); err != nil || got != "1.1.0-beta-2" {
		t.Errorf("with the switch: Latest = %q, %v; want the highest", got, err)
	}
}

// While a maker's newest prerelease waits its days, an older one is taken for a
// first install, never a nightly and never a build for another system.
func TestChoose_NoNightlyInPlaceOfAPrereleaseThatWaits(t *testing.T) {
	out := func(days int) string { return time.Now().Add(-time.Duration(days) * day).UTC().Format(time.RFC3339) }
	v := fakeSources(t, map[string]string{
		"registry.npmjs.org/x/latest":              `{"version":"1.0.0-rc.1"}`,
		"registry.npmjs.org/-/package/x/dist-tags": `{"latest":"1.0.0-rc.1","nightly":"1.0.0-nightly.77"}`,
		"registry.npmjs.org/x": fmt.Sprintf(`{"versions":{"1.0.0-rc.1":{},"1.0.0-nightly.77":{},"1.0.0-beta.4":{},"1.0.0-beta.4-win32-x64":{}},"time":{"1.0.0-rc.1":%q,"1.0.0-nightly.77":%q,"1.0.0-beta.4":%q,"1.0.0-beta.4-win32-x64":%q}}`,
			out(1), out(5), out(9), out(9)),
	})
	d, err := v.Choose(t.Context(), &Tool{Source: "npm:x"}, nil, 3*day, offer{})
	if err != nil || d.take != "1.0.0-beta.4" || d.waiting != "1.0.0-rc.1" {
		t.Errorf("Choose = %+v, %v; want 1.0.0-beta.4 while 1.0.0-rc.1 waits", d, err)
	}
}

func TestReleaseTag(t *testing.T) {
	for tag, want := range map[string]string{
		"go1.28rc1": "go1.28", "v1.36.0-rc.1": "v1.36.0", "k3s-v1.30.0-rc1": "k3s-v1.30.0", "v2.0.0": "v2.0.0", "nightly": "nightly", "nightly-6435f8": "nightly-6435f8", "v1.31.0-rc1+k3s1": "v1.31.0+k3s1",
	} {
		if got := releaseTag(tag); got != want {
			t.Errorf("releaseTag(%q) = %q, want %q", tag, got, want)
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
		_, err := newTestVersionResolver(srv.Client()).Latest(t.Context(), &Tool{Source: source, Version: "v0.9.0"}, nil)
		if err == nil || errors.Is(err, errOnlyPrereleases) != only {
			t.Errorf("%s: Latest = %v, want an error that names prereleases: %v", source, err, only)
		}
	}
	releases = `[{"tag_name":"v1.0.0-rc.1","prerelease":true,"draft":true}]`
	if _, err := newTestVersionResolver(srv.Client()).Latest(t.Context(), &Tool{Source: "release:github/o/r"}, nil); errors.Is(err, errOnlyPrereleases) {
		t.Errorf("an unpublished prerelease: Latest = %v, want no word of prereleases", err)
	}
}

// TestUpdate_AToolOnAPrereleaseGoesOnUntilItsSwitchSaysNo pins the three states
// of the switch on an installed prerelease, and that it alone starts no job.
func TestUpdate_AToolOnAPrereleaseGoesOnUntilItsSwitchSaysNo(t *testing.T) {
	tool := func(version string) string { return "#!/bin/sh\necho tool " + version }
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch p := r.URL.Path; {
		case strings.HasSuffix(p, "/releases/latest"):
			fmt.Fprint(w, `{"tag_name":"v1.0.0"}`)
		case strings.HasSuffix(p, "/releases"):
			fmt.Fprint(w, `[{"tag_name":"v2.0.0-rc.2","prerelease":true,"assets":[{"name":"tool_2.0.0-rc.2.raw"}]},{"tag_name":"v1.0.0"}]`)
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
	set := func(on bool) {
		t.Helper()
		if job, err := e.Patch("tool", PatchRequest{Prereleases: &on}); err != nil || job != nil {
			t.Fatalf("Patch = %v, %v; want no job", job, err)
		}
		if got := rowOf(t, e).Prereleases; got != on {
			t.Errorf("the row says %v, want %v", got, on)
		}
	}
	if !rowOf(t, e).Prereleases {
		t.Error("the row of a tool on a prerelease says that it takes none")
	}
	update("v2.0.0-rc.2")
	set(false)
	update("v1.0.0")
	set(true)
	update("v2.0.0-rc.2")
}

// TestLatest_AMakerWhoseFinishedVersionsReadAsPrereleases: 4.7.1-stable is no
// prerelease, so its tool gets none.
func TestLatest_AMakerWhoseFinishedVersionsReadAsPrereleases(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/releases/latest") {
			fmt.Fprint(w, `{"tag_name":"4.7.2-stable"}`)
			return
		}
		fmt.Fprint(w, `[{"tag_name":"4.8-dev3","prerelease":true,"assets":[{"name":"tool"}]},{"tag_name":"4.7.2-stable"}]`)
	}))
	v, tool := newTestVersionResolver(srv.Client()), &Tool{Source: "release:github/o/r", Version: "4.7.1-stable"}
	d, err := v.Choose(t.Context(), tool, nil, 0, offer{})
	if err != nil || d.take != "4.7.2-stable" {
		t.Errorf("Choose = %q, %v; want the newest finished one", d.take, err)
	}
	if asked := v.Cached(tool, nil); asked.takesPrereleases(tool, nil) {
		t.Error("the row says that it takes prereleases")
	}
}

// A maker who has published prereleases alone leaves an installed one where it
// is when the switch is off; the job says why and does not fail.
func TestUpdate_KeepsAToolThatHasPrereleasesAlone(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `[{"tag_name":"v2.0.0-rc.1"}]`)
	}))
	e := newTestEngineClient(t, nil, srv.Client(), nil)
	seedManifest(t, e, map[string]Tool{"tool": {Source: "release:gitlab/o/tool", Version: "v2.0.0-beta.1", Prereleases: new(false)}})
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
	if _, err := e.Add(t.Context(), &AddRequest{Name: "x", Source: SourceManual, Version: "1", Install: "true", Prereleases: new(true)}); err == nil || !strings.Contains(err.Error(), "prereleases") {
		t.Errorf("Add = %v, want it refused", err)
	}
	seedManifest(t, e, map[string]Tool{"jq": {Source: "apt:jq", Version: "1.7", Disabled: true}})
	on := true
	if _, err := e.Patch("jq", PatchRequest{Prereleases: &on}); err == nil || !strings.Contains(err.Error(), "prereleases") {
		t.Errorf("Patch = %v, want it refused", err)
	}
}

// TestPrereleases_ReachTheRow pins the field's way through an add, a patch, the
// file and the list, by the name each of them uses.
func TestPrereleases_ReachTheRow(t *testing.T) {
	e := newTestEngine(t, nil)
	var add AddRequest
	if err := json.Unmarshal([]byte(`{"name":"x","source":"npm:x","version":"1.0.0","disabled":true,"prereleases":true}`), &add); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Add(t.Context(), &add); err != nil {
		t.Fatal(err)
	}
	said := func() (file, row bool) {
		t.Helper()
		data, err := os.ReadFile(e.store.manifestPath)
		if err != nil {
			t.Fatal(err)
		}
		listed, err := json.Marshal(rowOf(t, e))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(data), `"prereleases": true`), strings.Contains(string(listed), `"prereleases":true`)
	}
	if file, row := said(); !file || !row {
		t.Errorf("after the add: in tools.json %v, on the row %v; want both", file, row)
	}
	var patch PatchRequest
	if err := json.Unmarshal([]byte(`{"prereleases":false}`), &patch); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Patch("x", patch); err != nil {
		t.Fatal(err)
	}
	if file, row := said(); file || row {
		t.Errorf("after the patch: in tools.json %v, on the row %v; want neither", file, row)
	}
}

// A switch turned off while the version is looked up wins over the lookup.
func TestUpdate_ASwitchTurnedOffDuringTheLookupWins(t *testing.T) {
	var e *Engine
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		off := false
		if _, err := e.Patch("x", PatchRequest{Prereleases: &off}); err != nil {
			t.Errorf("Patch: %v", err)
		}
		fmt.Fprint(w, `{"latest":"1.0.0","next":"2.0.0-rc.1"}`)
	}))
	e = newTestEngineClient(t, nil, srv.Client(), nil)
	seedManifest(t, e, map[string]Tool{"x": {Source: "npm:x", Version: "1.0.0", Prereleases: new(true)}})
	job, err := e.Update()
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, e, job.ID)
	if got := rowOf(t, e).Version; got != "1.0.0" {
		t.Errorf("version = %s, want the row left alone", got)
	}
}

// TestNewestReleases_ReadsNoFurtherThanNeeded pins the walk: a page at a time,
// a move followed, a withheld list refused, an end after the last page.
func TestNewestReleases_ReadsNoFurtherThanNeeded(t *testing.T) {
	page := func(tag, next string) forgeapi.Page[forgeapi.Release] {
		return forgeapi.Page[forgeapi.Release]{Items: []forgeapi.Release{{TagName: tag}}, Next: forgeapi.Cursor(next)}
	}
	for name, tc := range map[string]struct {
		pages []forgeapi.Page[forgeapi.Release]
		until string
		want  []string
		fails bool
	}{
		"stops when it has enough":  {pages: []forgeapi.Page[forgeapi.Release]{page("a", "1"), page("b", "2"), page("c", "")}, until: "b", want: []string{"a", "b"}},
		"ends with the last page":   {pages: []forgeapi.Page[forgeapi.Release]{page("a", "1"), page("b", "")}, want: []string{"a", "b"}},
		"a withheld list is no end": {pages: []forgeapi.Page[forgeapi.Release]{{Partial: &forgeapi.Partial{Reason: forgeapi.PartialSSOWithheld}}}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			read := 0
			gh := &fakeForge{t: t, releases: func(forgeapi.RepoRef) (forgeapi.Page[forgeapi.Release], error) {
				read++
				return tc.pages[read-1], nil
			}}
			var got []string
			err := newForge(forgeapi.FamilyGitHub, gh, nil, slog.Default()).newestReleases(t.Context(), "o/r", 3, func(rels []forgeapi.Release) bool {
				got = append(got, rels[0].TagName)
				return rels[0].TagName == tc.until
			})
			if (err != nil) != tc.fails || !slices.Equal(got, tc.want) {
				t.Errorf("read %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	var asked []string
	gh := &fakeForge{t: t, releases: func(repo forgeapi.RepoRef) (forgeapi.Page[forgeapi.Release], error) {
		asked = append(asked, repo.Selector)
		if repo.Selector == "o/old" {
			to, err := forgeapi.RepoAt(forgeapi.FamilyGitHub, "o/new")
			if err != nil {
				return forgeapi.Page[forgeapi.Release]{}, err
			}
			return forgeapi.Page[forgeapi.Release]{Moved: &forgeapi.Move{To: &forgeapi.Repository{Ref: to}}}, nil
		}
		return page("v1", ""), nil
	}}
	if err := newForge(forgeapi.FamilyGitHub, gh, nil, slog.Default()).newestReleases(t.Context(), "o/old", 3, func([]forgeapi.Release) bool { return true }); err != nil || !slices.Equal(asked, []string{"o/old", "o/new"}) {
		t.Errorf("a moved repository: asked %q, %v; want its new home", asked, err)
	}
}

// PyPI's document for a busy package passes the limit of an ordinary answer.
func TestLatestPyPI_ReadsAllReleasesOfABusyPackage(t *testing.T) {
	doc := `{"info":{"version":"1.0.0"},"releases":{"1.0.0":[{"url":"` + strings.Repeat("x", versionResponseCap) + `"}],"2.0.0b1":[{}]}}`
	client := &http.Client{Transport: handlerTransport(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, doc) })}
	if got, err := newTestVersionResolver(client).Latest(t.Context(), &Tool{Source: "pip:x", Prereleases: new(true)}, nil); err != nil || got != "2.0.0b1" {
		t.Errorf("Latest = %q, %v; want 2.0.0b1", got, err)
	}
}
