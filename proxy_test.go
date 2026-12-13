package toolbelt

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestConfigProxy_ReachesTheEngineClient pins that Config.Proxy is what the
// engine's own fetches ask: a catalog refresh consults it for the refresh
// host before any dial, its refusal fails the fetch with ssrf's proxy text,
// and ssrf's own line goes to Config.Logger.
func TestConfigProxy_ReachesTheEngineClient(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	var logs lockedBuffer
	dir := t.TempDir()
	e, err := New(&Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"),
		Logger:  slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Refresh: &CatalogRefresh{URL: "https://catalog.example.test/tool-catalog.json"},
		Proxy: func(r *http.Request) (*url.URL, error) {
			mu.Lock()
			asked = append(asked, r.URL.Host)
			mu.Unlock()
			return nil, errors.New("proxy refused http://user:S3cretPW@proxy.example.test")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	jv, err := e.RefreshCatalog()
	if err != nil {
		t.Fatalf("RefreshCatalog: %v", err)
	}
	// ssrf's ProxyError renders a failing func as "ssrf proxy: func_failed",
	// never the func's own text.
	const want = "fetch catalog failed: ssrf proxy: func_failed"
	if final := waitJob(t, e, jv.ID); final.State != JobFailed || final.Error != want {
		t.Errorf("refresh = %s %q, want failed with %q", final.State, final.Error, want)
	}
	if got := logs.String(); !strings.Contains(got, "ssrf proxy failed") || strings.Contains(got, "S3cretPW") {
		t.Errorf("Config.Logger got %q, want ssrf's proxy line and no proxy password", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) == 0 || asked[0] != "catalog.example.test:443" {
		t.Errorf("proxy asked for %q, want the refresh host catalog.example.test:443", asked)
	}
}

// TestEngineClient_RedirectRefusalLogsToTheEngineLogger pins that the
// redirect policy's refusal line goes to the logger New passes, not
// slog.Default.
func TestEngineClient_RedirectRefusalLogsToTheEngineLogger(t *testing.T) {
	var logs lockedBuffer
	client := newEngineClient(nil, nil, slog.New(slog.NewTextHandler(&logs, nil)))
	first, _ := http.NewRequest(http.MethodGet, "https://github.com/o/r/releases/download/v1/a.zip", http.NoBody)
	hop, _ := http.NewRequest(http.MethodGet, "http://example.com/a.zip", http.NoBody)
	if err := client.CheckRedirect(hop, []*http.Request{first}); err == nil {
		t.Fatal("CheckRedirect admitted an http:// hop")
	}
	if !strings.Contains(logs.String(), "ssrf redirect blocked") {
		t.Errorf("engine logger got %q, want ssrf's redirect line", logs.String())
	}
}

// TestEngineClient_RedirectDropsTheReferer pins that a followed hop carries
// no Referer: net/http sets it to the previous URL, whose path and query can
// hold a credential.
func TestEngineClient_RedirectDropsTheReferer(t *testing.T) {
	client := newEngineClient(nil, nil, slog.New(slog.DiscardHandler))
	first, _ := http.NewRequest(http.MethodGet, "https://1.1.1.1/MARKER/catalog.json?token=MARKER", http.NoBody)
	hop, _ := http.NewRequest(http.MethodGet, "https://1.0.0.1/catalog.json", http.NoBody)
	hop.Header.Set("Referer", first.URL.String())
	if err := client.CheckRedirect(hop, []*http.Request{first}); err != nil {
		t.Fatalf("CheckRedirect = %v, want the https hop admitted", err)
	}
	if got := hop.Header.Values("Referer"); len(got) != 0 {
		t.Errorf("hop Referer = %q, want none", got)
	}
}
