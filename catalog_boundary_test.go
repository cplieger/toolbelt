package toolbelt

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const boundaryMarker = "notARealToken123"

// badSource is a source whose ref is outside the npm grammar and carries a
// credential-shaped marker.
const badSource = "npm:https://u:" + boundaryMarker + "@h.invalid/x"

// TestRefreshRefusesAnInvalidSourceAndKeepsTheCatalog pins that a fetched
// catalog with an entry, unavailable entry or dependency outside its grammar
// is refused before publication, the current catalog stays, and neither the
// job nor CatalogInfo echoes the refused value.
func TestRefreshRefusesAnInvalidSourceAndKeepsTheCatalog(t *testing.T) {
	cases := map[string]struct {
		plant func(c *Catalog)
		want  string
	}{
		"entry source": {
			func(c *Catalog) { c.Entries["filler-001"] = CatalogEntry{Name: "filler-001", Source: badSource} },
			"entries.filler-001.source: npm source must be",
		},
		"unavailable source": {
			func(c *Catalog) {
				c.Unavailable = map[string]CatalogEntry{"gone": {Name: "gone", Reason: "core:gone", Source: "npm:" + boundaryMarker}}
			},
			"unavailable.gone.source: an unavailable entry carries no source",
		},
		"dependency name": {
			func(c *Catalog) {
				c.Entries["filler-002"] = CatalogEntry{Name: "filler-002", Source: "npm:filler-002", Requires: []string{"x/y/" + boundaryMarker}}
			},
			"entries.filler-002.requires: requires[0] is not a valid tool name",
		},
		"entry key": {
			func(c *Catalog) { c.Entries["a/b/"+boundaryMarker] = CatalogEntry{Source: "npm:x"} },
			"entries: key 0 in sorted order is not a valid tool name",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fresh := bigCatalog("new-marker", "2026-12-01T00:00:00Z")
			tc.plant(fresh)
			body := catalogJSON(t, fresh)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(body)
			}))
			t.Cleanup(srv.Close)
			dir := t.TempDir()
			e := newRefreshEngine(t, &Config{
				ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"),
				CatalogPath: writeBaked(t, dir, bigCatalog("old-marker", "2026-01-01T00:00:00Z")),
				Refresh:     &CatalogRefresh{URL: srv.URL},
			})
			final := refreshAndWait(t, e)
			if final.State != JobFailed || !strings.Contains(final.Error, tc.want) {
				t.Errorf("job = %s %q, want a failure naming %q", final.State, final.Error, tc.want)
			}
			if _, ok := e.cat().Lookup("old-marker"); !ok {
				t.Error("the current catalog was not kept")
			}
			if _, err := os.Stat(filepath.Join(dir, cachedCatalogName)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the refused catalog was cached: %v", err)
			}
			seen := final.Error + strings.Join(final.OutputTail, "\n") + e.CatalogInfo().LastError
			if strings.Contains(seen, boundaryMarker) {
				t.Errorf("the refused value was echoed: %q", seen)
			}
		})
	}
}

// TestCacheReloadRefusesAnInvalidCatalog pins that a cached catalog outside
// the grammar is not published at boot, whatever its stamp, and the warning
// does not echo it.
func TestCacheReloadRefusesAnInvalidCatalog(t *testing.T) {
	dir := t.TempDir()
	cached := bigCatalog("cached-marker", "2026-12-01T00:00:00Z")
	cached.Entries["filler-001"] = CatalogEntry{Name: "filler-001", Source: badSource}
	if err := os.WriteFile(filepath.Join(dir, cachedCatalogName), catalogJSON(t, cached), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &logCapture{}
	e := newRefreshEngine(t, &Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"),
		CatalogPath: writeBaked(t, dir, bigCatalog("old-marker", "2026-01-01T00:00:00Z")),
		Refresh:     &CatalogRefresh{URL: "https://h.invalid/catalog.json"},
		Logger:      slog.New(logs),
	})
	if _, ok := e.cat().Lookup("cached-marker"); ok {
		t.Error("the invalid cached catalog was published")
	}
	if e.CatalogInfo().Source != CatalogSourceBaked {
		t.Errorf("source = %s, want baked", e.CatalogInfo().Source)
	}
	if !logs.has("WARN", "tools.catalog_cache.unusable", "entries.filler-001.source") {
		t.Errorf("no warning naming the field: %v", logs.all())
	}
	for _, line := range logs.all() {
		if strings.Contains(line, boundaryMarker) {
			t.Errorf("log echoes the refused value: %q", line)
		}
	}
}

// TestOverlayReplacementIsValidatedBeforeTheResolver pins that an overlay is
// checked whole before the first merge or resolver call, at compile time
// (ApplyOverlay) and at runtime (the engine's overlay files).
func TestOverlayReplacementIsValidatedBeforeTheResolver(t *testing.T) {
	overlays := map[string]string{
		"source":     `{"entries":{"good":{"source":"aqua:o/r"},"widget":{"source":"` + badSource + `"}}}`,
		"requires":   `{"entries":{"good":{"source":"aqua:o/r"},"widget":{"source":"npm:widget","requires":["../` + boundaryMarker + `"]}}}`,
		"alias":      `{"entries":{"good":{"source":"aqua:o/r"},"widget":{"description":"d","aliases":["a b ` + boundaryMarker + `"]}}}`,
		"key":        `{"entries":{"good":{"source":"aqua:o/r"},"a/b/` + boundaryMarker + `":{"source":"npm:x"}}}`,
		"entry name": `{"entries":{"good":{"source":"aqua:o/r"},"widget":{"name":"../` + boundaryMarker + `","source":"npm:widget"}}}`,
	}
	for name, ov := range overlays {
		t.Run("ApplyOverlay "+name, func(t *testing.T) {
			c := &Catalog{Entries: map[string]CatalogEntry{"widget": {Name: "widget", Source: "npm:widget"}}}
			calls := 0
			err := ApplyOverlay(c, []byte(ov), func(string) (*AquaPackage, error) {
				calls++
				return &AquaPackage{}, nil
			})
			if err == nil || strings.Contains(err.Error(), boundaryMarker) {
				t.Errorf("ApplyOverlay = %v, want a refusal without the value", err)
			}
			if calls != 0 {
				t.Errorf("resolver called %d times before the refusal", calls)
			}
			if _, ok := c.Entries["good"]; ok {
				t.Error("an entry was merged before the refusal")
			}
		})
	}
	for name, doc := range map[string]string{"engine overlay file": overlays["source"], "malformed engine overlay file": "{broken"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			ovPath := filepath.Join(dir, "overlay.json")
			if err := os.WriteFile(ovPath, []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, cachedCatalogName), catalogJSON(t, bigCatalog("new-marker", "2026-02-01T00:00:00Z")), 0o600); err != nil {
				t.Fatal(err)
			}
			logs := &logCapture{}
			e := newRefreshEngine(t, &Config{
				ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"),
				CatalogPath:     writeBaked(t, dir, bigCatalog("old-marker", "2026-01-01T00:00:00Z")),
				CatalogOverlays: []string{ovPath},
				Refresh:         &CatalogRefresh{URL: "https://example.invalid/catalog.json"},
				Logger:          slog.New(logs),
			})
			if _, ok := e.cat().Lookup("good"); ok {
				t.Error("the refused overlay was applied")
			}
			if e.CatalogInfo().Source != CatalogSourceCached {
				t.Errorf("source = %q, want the cache used without the overlay", e.CatalogInfo().Source)
			}
			if !logs.has("ERROR", "tools.overlay.left_out", "overlay=overlay.json", "reason=") || strings.Count(strings.Join(logs.all(), "\n"), "tools.overlay.left_out") != 1 {
				t.Errorf("logs = %q, want one line naming the file and why", logs.all())
			}
			for _, line := range logs.all() {
				if strings.Contains(line, boundaryMarker) || strings.Contains(line, dir) {
					t.Errorf("log echoes the refused value or a server path: %q", line)
				}
			}
		})
	}
}

// TestUnavailableEntryMayNotCarryASource pins that a catalog whose
// unavailable map holds a source is refused, so search can never publish one.
func TestUnavailableEntryMayNotCarryASource(t *testing.T) {
	doc := `{"entries":{},"unavailable":{"gone":{"name":"gone","reason":"core:gone","source":"npm:gone"}}}`
	_, err := parseCatalog([]byte(doc))
	if err == nil || err.Error() != "unavailable.gone.source: an unavailable entry carries no source" {
		t.Errorf("parseCatalog = %v", err)
	}
}

// TestCatalogRefusesANameInBothMaps pins that a loaded catalog may not offer
// one tool as both installable and unavailable.
func TestCatalogRefusesANameInBothMaps(t *testing.T) {
	doc := `{"entries":{"jq":{"name":"jq","source":"npm:jq"}},"unavailable":{"jq":{"name":"jq","reason":"core:jq"}}}`
	_, err := parseCatalog([]byte(doc))
	if err == nil || err.Error() != "unavailable.jq: the name is also in entries" {
		t.Errorf("parseCatalog = %v", err)
	}
	// A key outside the grammar in both maps is refused by the grammar check,
	// which runs first, so the overlap message never prints it.
	bad := `a/b/` + boundaryMarker
	doc = `{"entries":{"` + bad + `":{"source":"npm:x"}},"unavailable":{"` + bad + `":{"reason":"core:x"}}}`
	if _, err := parseCatalog([]byte(doc)); err == nil || strings.Contains(err.Error(), boundaryMarker) {
		t.Errorf("parseCatalog = %v, want a refusal that names no unvalidated key", err)
	}
}

// TestCatalogDependencyNamesAreCheckedBeforePlanning pins that a catalog
// entry's requires names are checked at load, so closure planning only walks
// tool names.
func TestCatalogDependencyNamesAreCheckedBeforePlanning(t *testing.T) {
	doc := `{"entries":{"app":{"name":"app","source":"npm:app","requires":["node","a b"]}}}`
	_, err := parseCatalog([]byte(doc))
	if err == nil || err.Error() != "entries.app.requires: requires[1] is not a valid tool name, which is "+toolNameGrammarText+toolRefHintText {
		t.Errorf("parseCatalog = %v", err)
	}
}

// TestVerifyRefusesAnInvalidEntry pins that verify fails a catalog the engine
// would refuse to load even when the bad entry is not required, and reports
// a required name outside the grammar by its index.
func TestVerifyRefusesAnInvalidEntry(t *testing.T) {
	c := &Catalog{Entries: map[string]CatalogEntry{
		"widget": {Name: "widget", Source: "npm:widget"},
		"other":  {Name: "other", Source: badSource},
	}}
	errs := VerifyCatalog(c, []string{"widget", "a b " + boundaryMarker})
	got := errors.Join(errs...)
	if len(errs) != 2 || got == nil {
		t.Fatalf("VerifyCatalog = %v, want two errors", errs)
	}
	for _, want := range []string{"entries.other.source: npm source must be", "require[1] is not a valid tool name"} {
		if !strings.Contains(got.Error(), want) {
			t.Errorf("VerifyCatalog = %q, want %q", got, want)
		}
	}
	if strings.Contains(got.Error(), boundaryMarker) {
		t.Errorf("VerifyCatalog echoes the refused value: %q", got)
	}
}

// TestTemplateEnableValidatesTheMergedRow pins that a template is enabled
// only when its row, completed by the catalog, passes the manifest checks:
// a Debian-style version the catalog's npm source refuses blocks the enable,
// by Patch and by the install plan, and the template stays disabled.
func TestTemplateEnableValidatesTheMergedRow(t *testing.T) {
	cat := &Catalog{Entries: map[string]CatalogEntry{
		"widget": {Name: "widget", Source: "npm:widget"},
	}}
	setup := func(t *testing.T) *Engine {
		t.Helper()
		e := newTestEngine(t, cat)
		err := e.store.MutateManifest(func(m *Manifest) error {
			m.Tools["widget"] = Tool{Version: "1:2.3", Disabled: true}
			app := manualEntry("app")
			app.Requires = []string{"widget"}
			m.Tools["app"] = app
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	stillDisabled := func(t *testing.T, e *Engine) {
		t.Helper()
		m, err := e.store.LoadManifest()
		if err != nil {
			t.Fatal(err)
		}
		if !m.Tools["widget"].Disabled {
			t.Error("the template was enabled")
		}
	}
	t.Run("Patch", func(t *testing.T) {
		e := setup(t)
		enabled := false
		_, err := e.Patch("widget", PatchRequest{Disabled: &enabled})
		if err == nil || !strings.Contains(err.Error(), "tools.widget.version") {
			t.Errorf("Patch = %v, want a refusal naming tools.widget.version", err)
		}
		stillDisabled(t, e)
	})
	t.Run("install plan", func(t *testing.T) {
		e := setup(t)
		job, err := e.Install("app")
		if err != nil {
			t.Fatal(err)
		}
		final := waitJob(t, e, job.ID)
		if final.State != JobFailed || !strings.Contains(final.Error, "tools.widget.version") {
			t.Errorf("job = %s %q, want a failure naming tools.widget.version", final.State, final.Error)
		}
		stillDisabled(t, e)
	})
}

// TestOverlayResolverCauseIsNotEchoed pins that a resolver failure is
// reported as a fixed class naming the tool, with the resolver's own error,
// which can quote the unvalidated ref, kept only as the cause.
func TestOverlayResolverCauseIsNotEchoed(t *testing.T) {
	cause := errors.New("cannot read https://h.invalid/" + boundaryMarker)
	c := &Catalog{Entries: map[string]CatalogEntry{}}
	err := ApplyOverlay(c, []byte(`{"entries":{"widget":{"source":"aqua:o/r"}}}`), func(string) (*AquaPackage, error) {
		return nil, cause
	})
	if err == nil || strings.Contains(err.Error(), boundaryMarker) || !strings.Contains(err.Error(), `overlay "widget": aqua definition not resolved`) {
		t.Errorf("ApplyOverlay = %v, want the fixed resolution class", err)
	}
	if !errors.Is(err, cause) {
		t.Errorf("errors.Is(%v, cause) = false, want the resolver's error kept", err)
	}
}
