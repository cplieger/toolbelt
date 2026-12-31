package toolbelt

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/ssrf/v2"
)

// bigCatalog builds a catalog document above the structural entry floor,
// with a marker entry for swap and Require assertions.
func bigCatalog(marker, generated string) *Catalog {
	c := &Catalog{
		Refs:      map[string]string{"mise": marker},
		Commits:   map[string]string{"mise": "c0ffee"},
		Generated: generated,
		Entries:   map[string]CatalogEntry{},
	}
	for i := range minCatalogEntries {
		name := fmt.Sprintf("filler-%03d", i)
		c.Entries[name] = CatalogEntry{Name: name, Source: "npm:" + name}
	}
	c.Entries[marker] = CatalogEntry{Name: marker, Source: "npm:" + marker, Description: "marker"}
	return c
}

func catalogJSON(t *testing.T, c *Catalog) []byte {
	t.Helper()
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// newRefreshEngine builds an engine with the refresh subsystem wired,
// a plain HTTP client (httptest is loopback, which the production SSRF
// transport rightly blocks), and initCatalog run against cfg.
func newRefreshEngine(t *testing.T, cfg *Config) *Engine {
	t.Helper()
	dir := cfg.ConfigDir
	// Same rule as production: a nil Logger means slog.Default().
	log := cmp.Or(cfg.Logger, slog.Default())
	st := newStore(dir, nil, log)
	if err := st.initFiles(); err != nil {
		t.Fatal(err)
	}
	toolsDir := filepath.Join(dir, "tools")
	if err := os.MkdirAll(filepath.Join(toolsDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	e := &Engine{
		store:           st,
		catalogOverlays: cfg.CatalogOverlays,
		client:          http.DefaultClient,
		versions:        newTestVersionResolver(http.DefaultClient),
		log:             log,
		configDir:       dir,
		toolsDir:        toolsDir,
	}
	e.refresh.Store(newRefreshSource(cfg.Refresh))
	e.initLife()
	e.initCatalog(cfg)
	e.inst = &installer{toolsDir: toolsDir, client: http.DefaultClient, output: func(string) {}}
	e.queue = newJobQueue(nil, nil, log, e.executeJob)
	e.startCatalogSchedule()
	t.Cleanup(func() { shutdownForTest(t, e) })
	return e
}

func writeBaked(t *testing.T, dir string, c *Catalog) string {
	t.Helper()
	path := filepath.Join(dir, "baked-catalog.json")
	if err := os.WriteFile(path, catalogJSON(t, c), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func refreshAndWait(t *testing.T, e *Engine) *Job {
	t.Helper()
	jv, err := e.RefreshCatalog()
	if err != nil {
		t.Fatalf("RefreshCatalog: %v", err)
	}
	return waitJob(t, e, jv.ID)
}

func TestApplyOverlay(t *testing.T) {
	base := func() *Catalog {
		return &Catalog{Entries: map[string]CatalogEntry{
			"tool-a": {Name: "tool-a", Source: "npm:tool-a", Description: "old"},
		}}
	}

	t.Run("display patch merges onto existing entry", func(t *testing.T) {
		c := base()
		ov := []byte(`{"entries":{"tool-a":{"description":"new","featured":true,"lsp":true,` +
			`"essential":true,"requires":["node"],"probe":"tool-a --version"}}}`)
		if err := ApplyOverlay(c, ov, nil); err != nil {
			t.Fatal(err)
		}
		got := c.Entries["tool-a"]
		if got.Description != "new" || !got.Featured || !got.Lsp || got.Source != "npm:tool-a" {
			t.Errorf("merge wrong: %+v", got)
		}
		// essential is the only field here with a REFUSAL behind it: the
		// engine declines to remove the entry (ErrEssential), and a
		// consumer withholds the delete control. Dropped, the protection
		// is inert and nothing on the row says so.
		if !got.Essential {
			t.Errorf("Essential = false, want the patch's true")
		}
		// requires drives the dependency install order and probe decides
		// what install verification executes: a patch that declares
		// either and is silently dropped leaves the entry installing (and
		// verifying) as if the consumer had said nothing.
		if !slices.Equal(got.Requires, []string{"node"}) {
			t.Errorf("Requires = %v, want [node]", got.Requires)
		}
		if got.Probe != "tool-a --version" {
			t.Errorf("Probe = %q, want %q", got.Probe, "tool-a --version")
		}
	})

	t.Run("patch on unknown tool errors", func(t *testing.T) {
		c := base()
		ov := []byte(`{"entries":{"ghost":{"description":"x"}}}`)
		if err := ApplyOverlay(c, ov, nil); err == nil {
			t.Error("want error for unknown tool patch")
		}
	})

	t.Run("source-bearing entry replaces and indexes aliases", func(t *testing.T) {
		c := base()
		ov := []byte(`{"entries":{"tool-b":{"source":"manual","install":"true","aliases":["tb"]}}}`)
		if err := ApplyOverlay(c, ov, nil); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.Lookup("tb"); !ok {
			t.Error("alias tb not indexed after overlay")
		}
		if c.Entries["tool-b"].Name != "tool-b" {
			t.Errorf("name not stamped: %+v", c.Entries["tool-b"])
		}
	})

	t.Run("aqua source without definition needs a resolver", func(t *testing.T) {
		c := base()
		ov := []byte(`{"entries":{"tool-c":{"source":"aqua:owner/repo"}}}`)
		if err := ApplyOverlay(c, ov, nil); err == nil {
			t.Error("want error: aqua source, no embedded definition, nil resolver")
		}
		called := ""
		resolver := func(ref string) (*AquaPackage, error) {
			called = ref
			return &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "owner", RepoName: "repo"}, nil
		}
		if err := ApplyOverlay(c, ov, resolver); err != nil {
			t.Fatal(err)
		}
		if called != "owner/repo" {
			t.Errorf("resolver called with %q", called)
		}
		if c.Entries["tool-c"].Aqua == nil {
			t.Error("resolved definition not attached")
		}
	})

	t.Run("broken overlay JSON errors", func(t *testing.T) {
		c := base()
		if err := ApplyOverlay(c, []byte("{"), nil); err == nil {
			t.Error("want parse error")
		}
	})
}

func TestParseCatalog(t *testing.T) {
	t.Run("nil entries normalize", func(t *testing.T) {
		c, err := parseCatalog([]byte(`{"refs":{"mise":"v1"},"commits":{"mise":"c0ffee"}}`))
		if err != nil {
			t.Fatal(err)
		}
		if c.Entries == nil {
			t.Error("entries not normalized")
		}
	})
	t.Run("broken JSON errors", func(t *testing.T) {
		if _, err := parseCatalog([]byte("nope")); err == nil {
			t.Error("want error")
		}
	})
	for name, tc := range map[string]struct{ doc, want string }{
		"a commit that names no ref": {`{"refs":{"mise":"v1"},"commits":{"aqua":"c0ffee"}}`, "names no ref"},
		"a commit that is not hex":   {`{"refs":{"mise":"v1"},"commits":{"mise":"HEAD"}}`, "is not 4 to 64 hex digits"},
		"a commit too short":         {`{"refs":{"mise":"v1"},"commits":{"mise":"abc"}}`, "is not 4 to 64 hex digits"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseCatalog([]byte(tc.doc)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("parseCatalog(%s) = %v, want a refusal containing %q", tc.doc, err, tc.want)
			}
		})
	}
}

func TestInitCatalogBootOrder(t *testing.T) {
	t.Run("no refresh config loads baked only", func(t *testing.T) {
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("baked-marker", "g1"))
		e := newRefreshEngine(t, &Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked})
		if _, ok := e.cat().Lookup("baked-marker"); !ok {
			t.Error("baked catalog not loaded")
		}
		if info := e.CatalogInfo(); info.Source != CatalogSourceBaked || info.Scheduled {
			t.Errorf("info = %+v", info)
		}
	})

	t.Run("valid cache preferred over baked", func(t *testing.T) {
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("baked-marker", "g1"))
		cached := catalogJSON(t, bigCatalog("cached-marker", "g2"))
		if err := os.WriteFile(filepath.Join(dir, cachedCatalogName), cached, 0o600); err != nil {
			t.Fatal(err)
		}
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			Refresh: &CatalogRefresh{URL: "https://example.invalid/catalog.json", Require: []string{"cached-marker"}},
		})
		if _, ok := e.cat().Lookup("cached-marker"); !ok {
			t.Error("cached catalog not loaded")
		}
		if info := e.CatalogInfo(); info.Source != CatalogSourceCached {
			t.Errorf("source = %s, want cached", info.Source)
		}
	})

	t.Run("corrupt cache falls back to baked", func(t *testing.T) {
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("baked-marker", "g1"))
		if err := os.WriteFile(filepath.Join(dir, cachedCatalogName), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			Refresh: &CatalogRefresh{URL: "https://example.invalid/catalog.json"},
		})
		if _, ok := e.cat().Lookup("baked-marker"); !ok {
			t.Error("baked fallback not loaded")
		}
		if info := e.CatalogInfo(); info.Source != CatalogSourceBaked {
			t.Errorf("source = %s, want baked", info.Source)
		}
	})

	t.Run("cache missing a required tool falls back to baked", func(t *testing.T) {
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("baked-marker", "g1"))
		cached := catalogJSON(t, bigCatalog("cached-marker", "g2"))
		if err := os.WriteFile(filepath.Join(dir, cachedCatalogName), cached, 0o600); err != nil {
			t.Fatal(err)
		}
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			Refresh: &CatalogRefresh{URL: "https://example.invalid/catalog.json", Require: []string{"not-there"}},
		})
		if info := e.CatalogInfo(); info.Source != CatalogSourceBaked {
			t.Errorf("source = %s, want baked", info.Source)
		}
	})

	t.Run("cache carrying a command falls back to baked", func(t *testing.T) {
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("baked-marker", "g1"))
		c := bigCatalog("cached-marker", "g2")
		c.Entries["cached-marker"] = CatalogEntry{Name: "cached-marker", Source: SourceManual, Install: "true"}
		if err := os.WriteFile(filepath.Join(dir, cachedCatalogName), catalogJSON(t, c), 0o600); err != nil {
			t.Fatal(err)
		}
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			Refresh: &CatalogRefresh{URL: "https://example.invalid/catalog.json"},
		})
		if info := e.CatalogInfo(); info.Source != CatalogSourceBaked {
			t.Errorf("source = %s, want baked", info.Source)
		}
	})

	t.Run("missing baked degrades to none", func(t *testing.T) {
		dir := t.TempDir()
		e := newRefreshEngine(t, &Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools")})
		if info := e.CatalogInfo(); info.Source != CatalogSourceNone || info.Entries != 0 {
			t.Errorf("info = %+v", info)
		}
	})

	t.Run("baked catalog newer than cache wins at boot", func(t *testing.T) {
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("baked-marker", "2026-07-22T10:00:00Z"))
		cached := catalogJSON(t, bigCatalog("cached-marker", "2026-07-01T10:00:00Z"))
		if err := os.WriteFile(filepath.Join(dir, cachedCatalogName), cached, 0o600); err != nil {
			t.Fatal(err)
		}
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			Refresh: &CatalogRefresh{URL: "https://example.invalid/catalog.json"},
		})
		if info := e.CatalogInfo(); info.Source != CatalogSourceBaked {
			t.Errorf("source = %s, want baked (newer image must not be downgraded)", info.Source)
		}
		if _, ok := e.cat().Lookup("baked-marker"); !ok {
			t.Error("baked catalog not chosen")
		}
	})

	t.Run("unknown-tool display patch is skipped, not fatal", func(t *testing.T) {
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("baked-marker", "g1"))
		ovPath := filepath.Join(dir, "overlay.json")
		ov := `{"entries":{"vanished-tool":{"description":"cosmetic"},"baked-marker":{"description":"patched"}}}`
		if err := os.WriteFile(ovPath, []byte(ov), 0o600); err != nil {
			t.Fatal(err)
		}
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			CatalogOverlays: []string{ovPath},
		})
		got, _ := e.cat().Lookup("baked-marker")
		if got.Description != "patched" {
			t.Errorf("surviving patch not applied: %+v", got)
		}
		if _, ok := e.cat().Lookup("vanished-tool"); ok {
			t.Error("skipped patch materialized an entry")
		}
	})

	t.Run("overlay failure is transactional at boot", func(t *testing.T) {
		// A source-bearing aqua entry without an embedded definition
		// fails (nil runtime resolver); the engine must fall back to
		// the ORIGINAL catalog, not a partially patched one.
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("baked-marker", "g1"))
		ovPath := filepath.Join(dir, "overlay.json")
		ov := `{"entries":{"baked-marker":{"description":"patched first"},"broken":{"source":"aqua:o/r"}}}`
		if err := os.WriteFile(ovPath, []byte(ov), 0o600); err != nil {
			t.Fatal(err)
		}
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			CatalogOverlays: []string{ovPath},
		})
		got, _ := e.cat().Lookup("baked-marker")
		if got.Description == "patched first" {
			t.Error("partial overlay leaked into the degraded catalog")
		}
		if _, ok := e.cat().Lookup("broken"); ok {
			t.Error("failed overlay entry materialized")
		}
	})

	t.Run("overlays apply to baked catalog at boot", func(t *testing.T) {
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("baked-marker", "g1"))
		ovPath := filepath.Join(dir, "overlay.json")
		ov := `{"entries":{"baked-marker":{"description":"patched","featured":true}}}`
		if err := os.WriteFile(ovPath, []byte(ov), 0o600); err != nil {
			t.Fatal(err)
		}
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			CatalogOverlays: []string{ovPath},
		})
		got, _ := e.cat().Lookup("baked-marker")
		if got.Description != "patched" || !got.Featured {
			t.Errorf("overlay not applied: %+v", got)
		}
	})
}

func TestCatalogRefreshJob(t *testing.T) {
	serve := func(t *testing.T, body []byte) *httptest.Server {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	setup := func(t *testing.T, url string, require []string) (*Engine, string) {
		t.Helper()
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("old-marker", "gen-old"))
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			Refresh: &CatalogRefresh{URL: url, Require: require},
		})
		return e, dir
	}

	t.Run("success swaps, caches, and records provenance", func(t *testing.T) {
		fresh := bigCatalog("new-marker", "gen-new")
		srv := serve(t, catalogJSON(t, fresh))
		e, dir := setup(t, srv.URL, []string{"new-marker"})

		final := refreshAndWait(t, e)
		if final.State != JobDone {
			t.Errorf("job = %s (%s)", final.State, final.Error)
		}
		if _, ok := e.cat().Lookup("new-marker"); !ok {
			t.Error("catalog not swapped")
		}
		if _, ok := e.cat().Lookup("old-marker"); ok {
			t.Error("old catalog still visible")
		}
		info := e.CatalogInfo()
		if info.Source != CatalogSourceRemote || info.FetchedAt == 0 || info.LastError != "" {
			t.Errorf("info = %+v", info)
		}
		cachedBytes, err := os.ReadFile(filepath.Join(dir, cachedCatalogName))
		if err != nil {
			t.Fatalf("cache not written: %v", err)
		}
		if !bytes.Equal(cachedBytes, catalogJSON(t, fresh)) {
			t.Error("cache is not a faithful copy of the fetched bytes")
		}
	})

	t.Run("the job output and last error omit the URL's credential", func(t *testing.T) {
		const marker = "notARealToken123"
		var calls atomic.Int32
		body := catalogJSON(t, bigCatalog("new-marker", "gen-new"))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)
		url := "http://" + marker + "@" + strings.TrimPrefix(srv.URL, "http://") + "/" + marker + "/catalog.json?token=" + marker
		e, _ := setup(t, url, nil)
		for _, want := range []string{JobFailed, JobDone} {
			final := refreshAndWait(t, e)
			if final.State != want {
				t.Fatalf("job = %s (%s), want %s", final.State, final.Error, want)
			}
			if !slices.ContainsFunc(final.OutputTail, func(l string) bool { return strings.Contains(l, "fetching") }) {
				t.Errorf("%s job output = %q, want a fetching line", want, final.OutputTail)
			}
			if tail := strings.Join(final.OutputTail, "\n"); strings.Contains(tail+final.Error, marker) {
				t.Errorf("%s job output %q or error %q carries the URL's credential", want, tail, final.Error)
			}
			if want == JobFailed {
				lastErr := e.CatalogInfo().LastError
				if lastErr == "" || strings.Contains(lastErr, marker) {
					t.Errorf("LastError = %q, want a failure that omits the URL's credential", lastErr)
				}
			}
		}
	})

	t.Run("a policy-refused URL names the refusal without quoting the URL", func(t *testing.T) {
		const marker = "notARealToken123"
		e, _ := setup(t, "http://example.com/"+marker+"/catalog.json", nil)
		e.client = newEngineClient(nil, nil)
		final := refreshAndWait(t, e)
		if final.State != JobFailed {
			t.Fatalf("job = %s, want failed", final.State)
		}
		lastErr := e.CatalogInfo().LastError
		if !strings.Contains(lastErr, "uses a protocol that is not allowed") {
			t.Errorf("LastError = %q, want the scheme refusal named", lastErr)
		}
		if tail := strings.Join(final.OutputTail, "\n"); strings.Contains(tail+final.Error+lastErr, marker) {
			t.Errorf("job output %q, error %q or LastError %q quotes the URL", tail, final.Error, lastErr)
		}
	})

	t.Run("a URL that does not parse fails without quoting it", func(t *testing.T) {
		const marker = "notARealToken123"
		e, _ := setup(t, "http://user:"+marker+"/catalog.json", nil)
		final := refreshAndWait(t, e)
		if final.State != JobFailed {
			t.Fatalf("job = %s, want failed", final.State)
		}
		lastErr := e.CatalogInfo().LastError
		if lastErr == "" || strings.Contains(final.Error+lastErr, marker) {
			t.Errorf("job error %q or LastError %q, want a failure that omits the URL", final.Error, lastErr)
		}
	})

	t.Run("invalid JSON keeps last good", func(t *testing.T) {
		srv := serve(t, []byte("<html>error page</html>"))
		e, _ := setup(t, srv.URL, nil)
		final := refreshAndWait(t, e)
		if final.State != JobFailed {
			t.Errorf("job = %s, want failed", final.State)
		}
		if _, ok := e.cat().Lookup("old-marker"); !ok {
			t.Error("current catalog lost on failed refresh")
		}
		if info := e.CatalogInfo(); info.LastError == "" || info.Source != CatalogSourceBaked {
			t.Errorf("info = %+v", info)
		}
	})

	t.Run("entry floor rejects a gutted catalog", func(t *testing.T) {
		small := &Catalog{Generated: "gen-small", Entries: map[string]CatalogEntry{
			"only": {Name: "only", Source: "npm:only"},
		}}
		srv := serve(t, catalogJSON(t, small))
		e, _ := setup(t, srv.URL, nil)
		if final := refreshAndWait(t, e); final.State != JobFailed {
			t.Errorf("job = %s, want failed", final.State)
		}
		if _, ok := e.cat().Lookup("old-marker"); !ok {
			t.Error("current catalog lost")
		}
	})

	t.Run("a fetched catalog carrying a command is refused by field", func(t *testing.T) {
		for field, set := range map[string]func(*CatalogEntry){
			"source":       func(e *CatalogEntry) { e.Source = SourceManual },
			"install":      func(e *CatalogEntry) { e.Install = "true" },
			"uninstall":    func(e *CatalogEntry) { e.Uninstall = "true" },
			"probe":        func(e *CatalogEntry) { e.Probe = "x" },
			"version_args": func(e *CatalogEntry) { e.VersionArgs = []string{"--version"} },
		} {
			t.Run(field, func(t *testing.T) {
				fresh := bigCatalog("new-marker", "gen-new")
				entry := fresh.Entries["new-marker"]
				set(&entry)
				fresh.Entries["new-marker"] = entry
				srv := serve(t, catalogJSON(t, fresh))
				e, dir := setup(t, srv.URL, nil)
				final := refreshAndWait(t, e)
				if want := "entries.new-marker." + field; final.State != JobFailed || !strings.Contains(final.Error, want) {
					t.Errorf("job = %s (%s), want failed naming %s", final.State, final.Error, want)
				}
				if _, ok := e.cat().Lookup("old-marker"); !ok {
					t.Error("current catalog lost")
				}
				if _, err := os.Stat(filepath.Join(dir, cachedCatalogName)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("refused catalog cached: %v", err)
				}
			})
		}
	})

	t.Run("an unavailable entry carrying a command is refused", func(t *testing.T) {
		fresh := bigCatalog("new-marker", "gen-new")
		fresh.Unavailable = map[string]CatalogEntry{"gone": {Name: "gone", Reason: "core:gone", Probe: "x"}}
		srv := serve(t, catalogJSON(t, fresh))
		e, _ := setup(t, srv.URL, nil)
		if final := refreshAndWait(t, e); final.State != JobFailed || !strings.Contains(final.Error, "unavailable.gone.probe") {
			t.Errorf("job = %s (%s), want failed naming unavailable.gone.probe", final.State, final.Error)
		}
	})

	t.Run("an overlay's manual recipe applies to a fetched catalog", func(t *testing.T) {
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("old-marker", "gen-old"))
		ovPath := filepath.Join(dir, "overlay.json")
		ov := `{"entries":{"local-tool":{"name":"local-tool","source":"manual","install":"true","probe":"local-tool"}}}`
		if err := os.WriteFile(ovPath, []byte(ov), 0o600); err != nil {
			t.Fatal(err)
		}
		srv := serve(t, catalogJSON(t, bigCatalog("new-marker", "gen-new")))
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			CatalogOverlays: []string{ovPath},
			Refresh:         &CatalogRefresh{URL: srv.URL, Require: []string{"local-tool"}},
		})
		if final := refreshAndWait(t, e); final.State != JobDone {
			t.Fatalf("job = %s (%s)", final.State, final.Error)
		}
		if got, _ := e.cat().Lookup("local-tool"); got.Install != "true" {
			t.Errorf("overlay recipe lost: %+v", got)
		}
	})

	t.Run("a catalog at exactly the entry floor is accepted", func(t *testing.T) {
		// The floor is a gutted-artifact check, not a size requirement:
		// refusing a catalog that sits exactly on it would reject a
		// publisher release for having one entry too few.
		atFloor := bigCatalog("new-marker", "gen-floor")
		delete(atFloor.Entries, "filler-000")
		if len(atFloor.Entries) != minCatalogEntries {
			t.Fatalf("fixture has %d entries, want exactly the floor %d", len(atFloor.Entries), minCatalogEntries)
		}
		srv := serve(t, catalogJSON(t, atFloor))
		e, _ := setup(t, srv.URL, nil)
		if final := refreshAndWait(t, e); final.State != JobDone {
			t.Errorf("job = %s (%s), want done", final.State, final.Error)
		}
		if _, ok := e.cat().Lookup("new-marker"); !ok {
			t.Error("catalog at the floor was not swapped in")
		}
	})

	t.Run("missing required tool rejects", func(t *testing.T) {
		srv := serve(t, catalogJSON(t, bigCatalog("new-marker", "gen-new")))
		e, _ := setup(t, srv.URL, []string{"old-marker"}) // fetched catalog lacks it
		if final := refreshAndWait(t, e); final.State != JobFailed {
			t.Errorf("job = %s, want failed", final.State)
		}
		if info := e.CatalogInfo(); info.Source != CatalogSourceBaked {
			t.Errorf("source = %s, want baked (no swap)", info.Source)
		}
	})

	t.Run("a repeated member rejects and keeps the current catalog", func(t *testing.T) {
		body := bytes.Replace(catalogJSON(t, bigCatalog("new-marker", "gen-new")),
			[]byte(`"entries":{`), []byte(`"entries":{"SECRET-dup":{},"SECRET-dup":{},`), 1)
		srv := serve(t, body)
		e, _ := setup(t, srv.URL, nil)
		final := refreshAndWait(t, e)
		if final.State != JobFailed || !strings.Contains(final.Error, "duplicate name at byte ") || strings.Contains(final.Error, "SECRET") {
			t.Errorf("job = %s (%s), want failed naming the repeat and not the key", final.State, final.Error)
		}
		if _, ok := e.cat().Lookup("old-marker"); !ok || e.CatalogInfo().Source != CatalogSourceBaked {
			t.Errorf("source = %s, want the baked catalog kept", e.CatalogInfo().Source)
		}
	})

	t.Run("oversized body rejects", func(t *testing.T) {
		srv := serve(t, bytes.Repeat([]byte("x"), maxCatalogBytes+1))
		e, _ := setup(t, srv.URL, nil)
		if final := refreshAndWait(t, e); final.State != JobFailed {
			t.Errorf("job = %s, want failed", final.State)
		}
	})

	t.Run("unchanged cache content short-circuits without swap", func(t *testing.T) {
		// The engine boots from a cache holding exactly the served bytes:
		// the refresh reports already-current, skips the swap, and still
		// bumps the freshness signal.
		body := catalogJSON(t, bigCatalog("new-marker", "gen-new"))
		srv := serve(t, body)
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("old-marker", "gen-old"))
		if err := os.WriteFile(filepath.Join(dir, cachedCatalogName), body, 0o600); err != nil {
			t.Fatal(err)
		}
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			Refresh: &CatalogRefresh{URL: srv.URL},
		})
		if info := e.CatalogInfo(); info.Source != CatalogSourceCached {
			t.Fatalf("source = %s, want cached", info.Source)
		}
		final := refreshAndWait(t, e)
		if final.State != JobDone {
			t.Errorf("job = %s (%s)", final.State, final.Error)
		}
		// A swap would report the remote source.
		if info := e.CatalogInfo(); info.FetchedAt == 0 || info.Source != CatalogSourceCached {
			t.Errorf("info = %+v, want the cached source kept and the currency check recorded", info)
		}
	})

	t.Run("cache bytes the boot refused are refused again", func(t *testing.T) {
		// The cache passes parsing but fails acceptance, so boot serves the
		// baked catalog; the same bytes fetched again must not read as
		// current against that cache.
		refused := bigCatalog("new-marker", "gen-new")
		refused.Entries["new-marker"] = CatalogEntry{Name: "new-marker", Source: SourceManual, Install: "true"}
		body := catalogJSON(t, refused)
		srv := serve(t, body)
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("old-marker", "gen-old"))
		if err := os.WriteFile(filepath.Join(dir, cachedCatalogName), body, 0o600); err != nil {
			t.Fatal(err)
		}
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			Refresh: &CatalogRefresh{URL: srv.URL},
		})
		if final := refreshAndWait(t, e); final.State != JobFailed {
			t.Errorf("job = %s, want failed: the boot refused these bytes", final.State)
		}
		if info := e.CatalogInfo(); info.Source != CatalogSourceBaked || info.LastError == "" {
			t.Errorf("info = %+v, want the baked catalog kept with the refusal recorded", info)
		}
	})

	t.Run("a newer baked catalog is kept over an older published one", func(t *testing.T) {
		srv := serve(t, catalogJSON(t, bigCatalog("new-marker", "2026-07-01T12:00:00Z")))
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("old-marker", "2026-08-01T12:00:00Z"))
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			Refresh: &CatalogRefresh{URL: srv.URL},
		})
		if final := refreshAndWait(t, e); final.State != JobDone {
			t.Errorf("job = %s (%s)", final.State, final.Error)
		}
		if _, ok := e.cat().Lookup("old-marker"); !ok {
			t.Error("the newer baked catalog was replaced by an older published one")
		}
		if info := e.CatalogInfo(); info.Source != CatalogSourceBaked || info.FetchedAt == 0 {
			t.Errorf("info = %+v, want baked with the check recorded", info)
		}
	})

	t.Run("an older published catalog carrying a script is refused under a newer baked one", func(t *testing.T) {
		older := bigCatalog("new-marker", "2026-07-01T12:00:00Z")
		older.Entries["new-marker"] = CatalogEntry{Name: "new-marker", Source: SourceManual, Install: "true"}
		srv := serve(t, catalogJSON(t, older))
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("old-marker", "2026-08-01T12:00:00Z"))
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			Refresh: &CatalogRefresh{URL: srv.URL},
		})
		if final := refreshAndWait(t, e); final.State != JobFailed {
			t.Errorf("job = %s, want failed: the document carries a script", final.State)
		}
		if info := e.CatalogInfo(); info.Source != CatalogSourceBaked || !strings.Contains(info.LastError, "entries.new-marker.source") {
			t.Errorf("info = %+v, want baked kept with the refusal recorded", info)
		}
	})

	t.Run("a fetched essential mark is dropped", func(t *testing.T) {
		fresh := bigCatalog("new-marker", "gen-new")
		marked := fresh.Entries["new-marker"]
		marked.Essential = true
		fresh.Entries["new-marker"] = marked
		srv := serve(t, catalogJSON(t, fresh))
		e, _ := setup(t, srv.URL, nil)
		if final := refreshAndWait(t, e); final.State != JobDone {
			t.Fatalf("job = %s (%s)", final.State, final.Error)
		}
		if got, _ := e.cat().Lookup("new-marker"); got.Essential {
			t.Error("new-marker is essential after the refresh, want the publisher's mark dropped")
		}
	})

	t.Run("published backends survive the refresh", func(t *testing.T) {
		fresh := bigCatalog("new-marker", "gen-new")
		fresh.Backends = map[string]string{SourceNpm: "new-marker"}
		srv := serve(t, catalogJSON(t, fresh))
		e, _ := setup(t, srv.URL, nil)
		if final := refreshAndWait(t, e); final.State != JobDone {
			t.Fatalf("job = %s (%s)", final.State, final.Error)
		}
		if got := e.cat().Backends[SourceNpm]; got != "new-marker" {
			t.Errorf("Backends[npm] = %q, want the published provider", got)
		}
	})

	t.Run("same generation with changed content still swaps", func(t *testing.T) {
		// A publisher bug reusing a generation stamp on different
		// content must not wedge consumers: the short-circuit keys on
		// cache bytes, not the stamp.
		clone := bigCatalog("would-be-new", "gen-old")
		srv := serve(t, catalogJSON(t, clone))
		e, _ := setup(t, srv.URL, nil)
		if final := refreshAndWait(t, e); final.State != JobDone {
			t.Errorf("job = %s (%s)", final.State, final.Error)
		}
		if _, ok := e.cat().Lookup("would-be-new"); !ok {
			t.Error("stamp-equal but content-different catalog was not swapped")
		}
	})

	t.Run("failed cache write repairs on the next refresh", func(t *testing.T) {
		// The live catalog came from these bytes, then the cache diverged
		// (the residue of a failed write): the same bytes fetched again
		// must fall through the short-circuit and re-persist the cache.
		fresh := bigCatalog("new-marker", "gen-new")
		body := catalogJSON(t, fresh)
		srv := serve(t, body)
		e, dir := setup(t, srv.URL, nil)
		if final := refreshAndWait(t, e); final.State != JobDone {
			t.Fatalf("first refresh = %s (%s)", final.State, final.Error)
		}
		if err := os.WriteFile(filepath.Join(dir, cachedCatalogName), []byte("{diverged"), 0o600); err != nil {
			t.Fatal(err)
		}
		if final := refreshAndWait(t, e); final.State != JobDone {
			t.Errorf("job = %s (%s)", final.State, final.Error)
		}
		cached, err := os.ReadFile(filepath.Join(dir, cachedCatalogName))
		if err != nil || !bytes.Equal(cached, body) {
			t.Errorf("cache not repaired: err=%v equal=%v", err, bytes.Equal(cached, body))
		}
	})

	t.Run("overlay re-applies to fetched catalog", func(t *testing.T) {
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("old-marker", "gen-old"))
		ovPath := filepath.Join(dir, "overlay.json")
		ov := `{"entries":{"new-marker":{"description":"patched by overlay"}}}`
		if err := os.WriteFile(ovPath, []byte(ov), 0o600); err != nil {
			t.Fatal(err)
		}
		srv := serve(t, catalogJSON(t, bigCatalog("new-marker", "gen-new")))
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			CatalogOverlays: []string{ovPath},
			Refresh:         &CatalogRefresh{URL: srv.URL},
		})
		// Boot overlay patching new-marker fails on the BAKED catalog
		// (unknown tool there), which is the degrade-and-continue path;
		// the refresh catalog HAS the entry, so the overlay must land.
		if final := refreshAndWait(t, e); final.State != JobDone {
			t.Errorf("job = %s (%s)", final.State, final.Error)
		}
		got, _ := e.cat().Lookup("new-marker")
		if got.Description != "patched by overlay" {
			t.Errorf("overlay not applied to fetched catalog: %+v", got)
		}
	})

	t.Run("unconfigured refresh refuses", func(t *testing.T) {
		dir := t.TempDir()
		e := newRefreshEngine(t, &Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools")})
		if _, err := e.RefreshCatalog(); err == nil {
			t.Error("want ErrRefreshNotConfigured")
		}
	})

	t.Run("cache round-trip: next boot loads the fetched catalog", func(t *testing.T) {
		// Real RFC 3339 stamps: newest-wins boot selection compares them
		// as strings, so the fetched catalog must be genuinely newer
		// than the baked one for the cache to win the reboot.
		fresh := bigCatalog("new-marker", "2026-07-22T12:00:00Z")
		srv := serve(t, catalogJSON(t, fresh))
		dir := t.TempDir()
		baked := writeBaked(t, dir, bigCatalog("old-marker", "2026-07-01T12:00:00Z"))
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			Refresh: &CatalogRefresh{URL: srv.URL, Require: []string{"new-marker"}},
		})
		if final := refreshAndWait(t, e); final.State != JobDone {
			t.Fatalf("refresh failed: %s", final.Error)
		}
		shutdownForTest(t, e)

		// A second engine on the same ConfigDir boots from the cache.
		e2 := newRefreshEngine(t, &Config{
			ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
			Refresh: &CatalogRefresh{URL: srv.URL, Require: []string{"new-marker"}},
		})
		if info := e2.CatalogInfo(); info.Source != CatalogSourceCached {
			t.Errorf("source = %s, want cached", info.Source)
		}
		if _, ok := e2.cat().Lookup("new-marker"); !ok {
			t.Error("cached refresh result not loaded on reboot")
		}
	})
}

func TestCatalogScheduleTicks(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		_, _ = w.Write(catalogJSON(t, bigCatalog("sched-marker", "gen-sched")))
	}))
	defer srv.Close()

	dir := t.TempDir()
	baked := writeBaked(t, dir, bigCatalog("old-marker", "gen-old"))
	logs := &logCapture{}
	e := newRefreshEngine(t, &Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
		Logger:  slog.New(logs),
		Refresh: &CatalogRefresh{URL: srv.URL, Interval: 50 * time.Millisecond},
	})
	if !e.CatalogInfo().Scheduled {
		t.Error("Scheduled not reported")
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if e.CatalogInfo().Source == CatalogSourceRemote {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := e.CatalogInfo().Source; got != CatalogSourceRemote {
		t.Errorf("scheduled refresh never landed (source=%s)", got)
	}
	mu.Lock()
	if hits == 0 {
		t.Error("server never hit")
	}
	mu.Unlock()
	shutdownForTest(t, e) // must stop the loop without hanging
	// A tick that queued its refresh must not also report that it could
	// not queue one: this line is the operator's only signal that the
	// background schedule has stopped working.
	if logs.has("WARN", "tools.catalog.refresh_not_queued") {
		t.Errorf("a successful tick reported a failure to enqueue: %v", logs.all())
	}
}

// TestCatalogSchedule_DoesNotFireOnStart pins CatalogRefresh.Interval's
// contract: the schedule's first refresh waits a whole interval, so a boot's
// own jobs are queued first. The interval is far longer than the window
// watched, jitter included.
func TestCatalogSchedule_DoesNotFireOnStart(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		_, _ = w.Write(catalogJSON(t, bigCatalog("sched-marker", "gen-sched")))
	}))
	defer srv.Close()
	dir := t.TempDir()
	baked := writeBaked(t, dir, bigCatalog("old-marker", "gen-old"))
	e := newRefreshEngine(t, &Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
		Refresh: &CatalogRefresh{URL: srv.URL, Interval: time.Hour},
	})
	time.Sleep(500 * time.Millisecond)
	mu.Lock()
	got := hits
	mu.Unlock()
	if got != 0 || e.CatalogInfo().Source == CatalogSourceRemote {
		t.Errorf("the schedule refreshed %d times within 500ms of start, want none before one interval", got)
	}
}

// TestCatalogSchedule_ZeroIntervalIsOnDemandOnly pins what CatalogInfo
// promises for the configuration most consumers ship: a refresh URL with
// no interval. Reporting a schedule that is not running tells an operator
// the catalog is being kept current when only an explicit RefreshCatalog
// will ever move it.
func TestCatalogSchedule_ZeroIntervalIsOnDemandOnly(t *testing.T) {
	dir := t.TempDir()
	baked := writeBaked(t, dir, bigCatalog("old-marker", "gen-old"))
	e := newRefreshEngine(t, &Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
		Refresh: &CatalogRefresh{URL: "https://example.test/catalog.json"},
	})
	if info := e.CatalogInfo(); info.Scheduled {
		t.Errorf("CatalogInfo().Scheduled = true for interval 0, want false (info = %+v)", info)
	}
}

func TestSetRefresh_TheNextFetchAsksTheNewAddress(t *testing.T) {
	var asked []string
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Host+r.URL.Path)
		marker := "new-marker"
		if r.URL.Path == "/lacks.json" {
			marker = "other-marker"
		}
		_, _ = w.Write(catalogJSON(t, bigCatalog(marker, "gen-new")))
	}))
	dir := t.TempDir()
	e := newRefreshEngine(t, &Config{
		ConfigDir: dir, CatalogPath: writeBaked(t, dir, bigCatalog("old-marker", "gen-old")),
		Refresh: &CatalogRefresh{URL: "https://old.example.com/c.json", Require: []string{"new-marker"}},
	})
	e.client = srv.Client()
	const secret = "https://user:sentinel@new.example.com/c.json?key=sentinel"
	if err := e.SetRefresh(secret, 0); err != nil {
		t.Fatal(err)
	}
	if j := refreshAndWait(t, e); j.State != JobDone {
		t.Fatalf("refresh = %s, %s", j.State, j.Error)
	}
	if want := []string{"new.example.com/c.json"}; !slices.Equal(asked, want) {
		t.Errorf("asked %v, want %v", asked, want)
	}
	if info := e.CatalogInfo(); info.URL != secret || info.Source != CatalogSourceRemote || info.Scheduled {
		t.Errorf("CatalogInfo = %+v, want the new address, taken from it, and no schedule", info)
	}
	if s := fmt.Sprintf("%+v", e.refresh.Load()); strings.Contains(s, "sentinel") {
		t.Errorf("the source shows its secret: %s", s)
	}
	if err := e.SetRefresh("https://new.example.com/lacks.json", 0); err != nil {
		t.Fatal(err)
	}
	if j := refreshAndWait(t, e); j.State != JobFailed || !strings.Contains(j.Error, "new-marker") {
		t.Errorf("refresh from a list without the required tool = %s, %q, want it refused by the names of New", j.State, j.Error)
	}
}

func TestSetRefresh_TheSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fetches atomic.Int64
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fetches.Add(1)
			_, _ = w.Write(catalogJSON(t, bigCatalog("marker", "gen")))
		}))
		dir := t.TempDir()
		const at = "https://example.com/c.json"
		e := newRefreshEngine(t, &Config{
			ConfigDir: dir, CatalogPath: writeBaked(t, dir, bigCatalog("marker", "gen")),
			Refresh: &CatalogRefresh{URL: at},
		})
		e.client = srv.Client()
		set := func(every time.Duration) {
			t.Helper()
			if err := e.SetRefresh(at, every); err != nil {
				t.Fatal(err)
			}
		}
		during := func(d time.Duration) int64 {
			before := fetches.Load()
			time.Sleep(d)
			synctest.Wait()
			return fetches.Load() - before
		}
		if n := during(48 * time.Hour); n != 0 {
			t.Errorf("%d fetches without a schedule, want none", n)
		}
		set(10 * time.Hour)
		// The jitter is a tenth either way.
		if n := during(8 * time.Hour); n != 0 {
			t.Errorf("%d fetches before the first interval was over, want none", n)
		}
		if n := during(4 * time.Hour); n != 1 {
			t.Errorf("%d fetches in the first interval, want 1", n)
		}
		set(time.Minute) // held to an hour
		if n := during(10 * time.Hour); n < 9 || n > 11 {
			t.Errorf("%d fetches in ten hours with the shortest interval, want about 10", n)
		}
		n := int64(0)
		for range 20 { // a save of the settings that changes nothing here
			set(time.Hour)
			n += during(30 * time.Minute)
		}
		if n < 9 || n > 11 {
			t.Errorf("%d fetches in ten hours with the same interval set again and again, want about 10", n)
		}
		set(0)
		if n := during(48 * time.Hour); n != 0 || e.CatalogInfo().Scheduled {
			t.Errorf("%d fetches after the schedule was switched off, scheduled %v, want none", n, e.CatalogInfo().Scheduled)
		}
	})
}

func TestSetRefresh_Refuses(t *testing.T) {
	dir := t.TempDir()
	const at = "https://example.com/c.json"
	e := newRefreshEngine(t, &Config{ConfigDir: dir, Refresh: &CatalogRefresh{URL: at}})
	for name, bad := range map[string]string{
		"nothing": "", "no HTTPS": "http://example.com/c.json", "at home": "https://192.168.1.4/c.json", "no address": "example.com",
		"another port": "https://example.com:8443/c.json", "no address at all": "https://user:sentinel@exa mple.com/%zz",
	} {
		t.Run(name, func(t *testing.T) {
			if err := CheckCatalogURL(bad); !errors.Is(err, ErrConfig) {
				t.Errorf("CheckCatalogURL(%q) = %v, want ErrConfig", bad, err)
			}
			if err := e.SetRefresh(bad, time.Hour); !errors.Is(err, ErrConfig) {
				t.Errorf("SetRefresh(%q) = %v, want ErrConfig", bad, err)
			} else if strings.Contains(err.Error(), "sentinel") {
				t.Errorf("the refusal shows a secret: %v", err)
			}
			if u := new(url.Error); errors.As(e.SetRefresh(bad, time.Hour), &u) {
				t.Errorf("the refusal carries the whole address: %v", u)
			}
			if info := e.CatalogInfo(); info.URL != at || info.Scheduled {
				t.Errorf("a refused address changed something: %+v", info)
			}
		})
	}
	shutdownForTest(t, e)
	if err := e.SetRefresh(at, time.Hour); !errors.Is(err, ErrShuttingDown) {
		t.Errorf("SetRefresh after Shutdown = %v, want ErrShuttingDown", err)
	}
	other := t.TempDir()
	if err := newRefreshEngine(t, &Config{ConfigDir: other}).SetRefresh(at, 0); !errors.Is(err, ErrRefreshNotConfigured) {
		t.Errorf("SetRefresh without Config.Refresh = %v, want ErrRefreshNotConfigured", err)
	}
}

func TestCheckCatalogURL_TakesThePublishedAddress(t *testing.T) {
	for _, good := range []string{DefaultCatalogURL, "https://example.com:443/c.json"} {
		if err := CheckCatalogURL(good); err != nil {
			t.Errorf("CheckCatalogURL(%q) = %v, want nil", good, err)
		}
	}
}

// What went wrong here is no failed call, and its text can hold a path. An empty field
// would look as if nobody knew why.
func TestJobFailed_AReasonTheLogMayNotSayIsLeftOut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"entries": {}}`)
	}))
	defer srv.Close()
	var log lockedBuffer
	e := newRefreshEngine(t, &Config{
		ConfigDir: t.TempDir(), Refresh: &CatalogRefresh{URL: srv.URL}, Logger: slog.New(slog.NewTextHandler(&log, nil)),
	})
	if j := refreshAndWait(t, e); j.State != JobFailed || j.Error == "" {
		t.Fatalf("refresh to a list with no tools = %s, %q, want failed with its reason", j.State, j.Error)
	}
	if got := log.String(); !strings.Contains(got, "tools.job.failed") || strings.Contains(got, "reason=") {
		t.Errorf("log = %s, want the failed job without a reason", got)
	}
}

func TestCatalogSwapIsRaceSafe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(catalogJSON(t, bigCatalog("race-marker", "gen-race")))
	}))
	defer srv.Close()
	dir := t.TempDir()
	baked := writeBaked(t, dir, bigCatalog("old-marker", "gen-old"))
	e := newRefreshEngine(t, &Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
		Refresh: &CatalogRefresh{URL: srv.URL},
	})

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = e.searchInstallable("marker")
					_ = e.CatalogInfo()
					_, _ = e.cat().Lookup("race-marker")
				}
			}
		})
	}
	for range 3 {
		if final := refreshAndWait(t, e); final.State != JobDone {
			t.Errorf("refresh: %s (%s)", final.State, final.Error)
		}
	}
	close(stop)
	wg.Wait()
}

// TestEngineClientPolicyComposition covers the production client's
// composed policy surface offline (the dial-time IP enforcement stays
// covered by the ssrf library's own suite): the transport must admit the
// published-catalog URL shapes and refuse plaintext, other schemes and
// private targets before a proxy is asked, and the redirect policy must
// accept the GitHub release-download hop chain. An admitted request stops
// at the stub proxy, so nothing leaves the test.
func TestEngineClientPolicyComposition(t *testing.T) {
	var asked atomic.Int32
	proxy := func(*http.Request) (*url.URL, error) {
		asked.Add(1)
		return nil, errors.New("the request stops at the proxy")
	}
	client := newEngineClient(proxy, slog.New(slog.DiscardHandler))
	// A per-attempt timeout of zero is no timeout at all: a stalled
	// release download would hold the single-flight job worker (and any
	// boot gate waiting on it) forever.
	if client.Timeout <= 0 {
		t.Errorf("client.Timeout = %s, want a positive per-attempt bound", client.Timeout)
	}
	cases := []struct {
		name string
		url  string
		kind ssrf.ErrorKind // the refusal before the proxy; zero when admitted
	}{
		{"published catalog", "https://github.com/cplieger/tool-catalog/releases/latest/download/tool-catalog.json", 0},
		{"release assets host", "https://release-assets.githubusercontent.com/github-production-release-asset/x", 0},
		{"objects host", "https://objects.githubusercontent.com/github-production-release-asset/x", 0},
		{"plaintext", "http://github.com/cplieger/tool-catalog/releases/latest/download/tool-catalog.json", ssrf.KindBadScheme},
		{"another scheme", "ftp://github.com/tool-catalog.json", ssrf.KindBadScheme},
		{"loopback", "https://127.0.0.1/tool-catalog.json", ssrf.KindNonPublicIP},
		{"private address", "https://192.168.1.10/tool-catalog.json", ssrf.KindNonPublicIP},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := asked.Load()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.url, http.NoBody)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			resp, err := client.Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			if tc.kind == 0 {
				pe, ok := errors.AsType[*ssrf.ProxyError](err)
				if asked.Load() == before || !ok || pe.Reason != ssrf.ProxyFuncFailed {
					t.Errorf("Do(%s) = %v, want it admitted as far as the proxy and the proxy's failure returned", tc.url, err)
				}
				return
			}
			if se, ok := errors.AsType[*ssrf.Error](err); !ok || se.Kind != tc.kind {
				t.Errorf("Do(%s) = %v, want an *ssrf.Error of kind %s", tc.url, err, tc.kind)
			}
			if asked.Load() != before {
				t.Errorf("Do(%s) asked the proxy, want the URL refused first", tc.url)
			}
		})
	}

	t.Run("a refusal closes the body and logs its reason, not the request", func(t *testing.T) {
		var logs lockedBuffer
		client := newEngineClient(proxy, slog.New(slog.NewTextHandler(&logs, nil)))
		body := &closeCounter{}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "ftp://SECRET-USER:SECRET-PASS@api.github.com/repos/o/r?sig=SECRET-QUERY", body)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
			t.Fatal("Do(ftp) succeeded, want a refusal")
		}
		if n := body.closes.Load(); n != 1 {
			t.Errorf("the request body was closed %d times, want once", n)
		}
		if got := logs.String(); strings.Count(got, "ssrf.request.blocked") != 1 || !strings.Contains(got, "reason=scheme") || strings.Contains(got, "SECRET") {
			t.Errorf("engine logger got %q, want one ssrf request line with reason=scheme and nothing of the request's credentials", got)
		}
	})

	first, _ := http.NewRequest(http.MethodGet,
		"https://github.com/cplieger/tool-catalog/releases/latest/download/tool-catalog.json", http.NoBody)
	hops := []struct {
		name string
		url  string
		kind ssrf.ErrorKind // zero when the hop is followed
	}{
		{"public release-asset hop", "https://release-assets.githubusercontent.com/github-production-release-asset/abc", 0},
		{"public plaintext hop", "http://objects.githubusercontent.com/github-production-release-asset/abc", ssrf.KindBadScheme},
		{"metadata-endpoint hop", "https://169.254.169.254/latest/meta-data", ssrf.KindNonPublicIP},
	}
	for _, h := range hops {
		t.Run(h.name, func(t *testing.T) {
			hop, _ := http.NewRequest(http.MethodGet, h.url, http.NoBody)
			err := client.CheckRedirect(hop, []*http.Request{first})
			if h.kind == 0 {
				if err != nil {
					t.Errorf("CheckRedirect(%s) = %v, want it followed", h.url, err)
				}
				return
			}
			if se, ok := errors.AsType[*ssrf.Error](err); !ok || se.Kind != h.kind {
				t.Errorf("CheckRedirect(%s) = %v, want an *ssrf.Error of kind %s", h.url, err, h.kind)
			}
		})
	}
}

type closeCounter struct{ closes atomic.Int32 }

func (*closeCounter) Read([]byte) (int, error) { return 0, io.EOF }

func (c *closeCounter) Close() error {
	c.closes.Add(1)
	return nil
}

func TestParseRequireList(t *testing.T) {
	got := ParseRequireList("# heading\n\n  gopls  \ngh\n# trailing\n\nnode")
	want := []string{"gopls", "gh", "node"}
	if !slices.Equal(got, want) {
		t.Errorf("ParseRequireList = %v, want %v", got, want)
	}
	if ParseRequireList("# only comments\n\n") != nil {
		t.Error("comment-only list should parse to nil")
	}
}

func TestClampRefresh(t *testing.T) {
	cases := map[string]struct {
		in, want time.Duration
	}{
		"zero stays off":                 {in: 0, want: 0},
		"negative stays off":             {in: -time.Hour, want: -time.Hour},
		"an in-range cadence passes":     {in: 12 * time.Hour, want: 12 * time.Hour},
		"a sub-floor interval clamps up": {in: 10 * time.Minute, want: MinCatalogRefresh},
		"an above-ceiling one clamps":    {in: 2400 * time.Hour, want: MaxCatalogRefresh},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			in := &CatalogRefresh{URL: "https://example.test/c.json", Interval: tc.in}
			var log lockedBuffer
			got := clampRefresh(in, slog.New(slog.NewTextHandler(&log, nil)))
			if told := strings.Contains(log.String(), "level=WARN"); told != (tc.want != tc.in) {
				t.Errorf("clampRefresh(%v) logged %q, want a warning only for one it moved", tc.in, log.String())
			}
			if got.Interval != tc.want {
				t.Errorf("clampRefresh(%v).Interval = %v, want %v", tc.in, got.Interval, tc.want)
			}
			if got.URL != in.URL {
				t.Errorf("clampRefresh dropped the URL: %q", got.URL)
			}
			if in.Interval != tc.in {
				t.Errorf("clampRefresh changed the caller's Interval to %v", in.Interval)
			}
		})
	}
	if clampRefresh(nil, slog.New(slog.DiscardHandler)) != nil {
		t.Error("clampRefresh(nil, slog.New(slog.DiscardHandler)) is not nil")
	}
	t.Run("New applies the clamp", func(t *testing.T) {
		dir := t.TempDir()
		in := &CatalogRefresh{URL: "https://example.test/c.json", Interval: 10 * time.Minute}
		e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Refresh: in})
		if err != nil {
			t.Fatal(err)
		}
		shutdownForTest(t, e)
		if got := e.refresh.Load().every; got != MinCatalogRefresh || in.Interval != 10*time.Minute {
			t.Errorf("engine interval %v, caller's %v, want %v and 10m", got, in.Interval, MinCatalogRefresh)
		}
	})
}

// TestOverlayPatchWithInvalidKeyIsNotEchoed pins that a file with a key that is
// no tool name is left out with a line that does not carry the key.
func TestOverlayPatchWithInvalidKeyIsNotEchoed(t *testing.T) {
	dir := t.TempDir()
	baked := writeBaked(t, dir, bigCatalog("old-marker", "gen-old"))
	ovPath := filepath.Join(dir, "overlay.json")
	ov := `{"entries":{"ghost\u001b[31mMARKER":{"description":"patch"}}}`
	if err := os.WriteFile(ovPath, []byte(ov), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &logCapture{}
	newRefreshEngine(t, &Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: baked,
		CatalogOverlays: []string{ovPath},
		Logger:          slog.New(logs),
	})
	if !logs.has("ERROR", "tools.overlay.left_out", "not a valid tool name") {
		t.Fatalf("no line on the file: %v", logs.all())
	}
	for _, line := range logs.all() {
		if strings.ContainsRune(line, 0x1b) || strings.Contains(line, "MARKER") {
			t.Errorf("warning carries the key: %q", line)
		}
	}
}

// TestRefreshCatalog_ReadsARepairedOverlay pins that a refresh over the same
// published bytes applies an overlay file that was broken at the last one.
func TestRefreshCatalog_ReadsARepairedOverlay(t *testing.T) {
	dir := t.TempDir()
	overlay := filepath.Join(dir, "overlay.json")
	write := func(doc string) {
		t.Helper()
		if err := os.WriteFile(overlay, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"entries":{"mine":{"source":"npm:mine","essentials":true}}}`)
	e := newRefreshEngine(t, &Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogOverlays: []string{overlay},
		Refresh: &CatalogRefresh{URL: serveCatalog(t, bigCatalog("new-marker", "gen-new"))},
	})
	refresh := func(leftOut bool) {
		t.Helper()
		final := refreshAndWait(t, e)
		if final.State != JobDone {
			t.Fatalf("refresh job = %s (%s)", final.State, final.Error)
		}
		if told := strings.Contains(strings.Join(final.OutputTail, "\n"), "an overlay file was left out"); told != leftOut {
			t.Errorf("output = %q, telling of a left-out file: %v, want %v", final.OutputTail, told, leftOut)
		}
	}
	refresh(true)
	if _, ok := e.cat().Lookup("mine"); ok {
		t.Fatal("the broken overlay was applied")
	}
	write(`{"entries":{"mine":{"source":"npm:mine","essential":true}}}`)
	refresh(false)
	if got, _ := e.cat().Lookup("mine"); !got.Essential {
		t.Errorf("mine = %+v after the repair, want it essential", got)
	}
}
