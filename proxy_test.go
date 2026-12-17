package toolbelt

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cplieger/go/ssrf/v2"
)

// TestConfigProxy_ReachesTheEngineClient pins that Config.Proxy is what the
// engine's own fetches ask: a catalog refresh consults it for the refresh
// host before any dial, its refusal fails the fetch with the proxy's fixed
// reason, and ssrf's own line goes to Config.Logger.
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
	const want = "fetch catalog failed at the outbound proxy: func_failed"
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

type recordingTransport struct {
	location string
	mu       sync.Mutex
	sent     []sentRequest
}

type sentRequest struct {
	url    string
	header http.Header
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.sent = append(r.sent, sentRequest{url: req.URL.String(), header: req.Header.Clone()})
	first := len(r.sent) == 1
	r.mu.Unlock()
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: req}
	if first {
		resp.StatusCode = http.StatusFound
		resp.Header.Set("Location", r.location)
	}
	return resp, nil
}

// TestEngineClient_RedirectKeepsTheTokenOnTheAPIHost drives a GitHub API asset
// download through the production client's GitHub transport and redirect
// policy: the token reaches api.github.com only, the asset host's hop carries
// neither the token nor a Referer, and a hop the policy refuses is never sent.
func TestEngineClient_RedirectKeepsTheTokenOnTheAPIHost(t *testing.T) {
	const (
		token = "ghp_test_MARKER"
		asset = "https://api.github.com/repos/o/r/releases/assets/1"
	)
	cases := []struct {
		name     string
		location string
		kind     ssrf.ErrorKind // the hop's refusal; zero when it is followed
	}{
		{"asset host", "https://objects.githubusercontent.com/github-production-release-asset/1", 0},
		{"plaintext hop", "http://objects.githubusercontent.com/github-production-release-asset/1", ssrf.KindBadScheme},
		{"loopback hop", "https://127.0.0.1/asset", ssrf.KindNonPublicIP},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingTransport{location: tc.location}
			client := engineClientOver(rec, ssrf.NewURLPolicy(), func(context.Context) (string, error) { return token, nil })
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, asset, http.NoBody)
			resp, err := client.Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if len(rec.sent) == 0 || rec.sent[0].url != asset || rec.sent[0].header.Get("Authorization") != "Bearer "+token {
				t.Fatalf("the first request was not the API request with the token: %d requests", len(rec.sent))
			}
			if tc.kind != 0 {
				if se, ok := errors.AsType[*ssrf.Error](err); !ok || se.Kind != tc.kind {
					t.Errorf("Do = %v, want an *ssrf.Error of kind %s", err, tc.kind)
				}
				if len(rec.sent) != 1 {
					t.Errorf("%d requests sent, want 1: the refused hop must not be sent", len(rec.sent))
				}
				return
			}
			if err != nil {
				t.Fatalf("Do = %v, want the asset hop followed", err)
			}
			if len(rec.sent) != 2 || rec.sent[1].url != tc.location {
				t.Fatalf("requests sent = %d, want the API request and then %s", len(rec.sent), tc.location)
			}
			for name, values := range rec.sent[1].header {
				if strings.EqualFold(name, "Referer") {
					t.Errorf("asset hop header %s = %q, want no Referer header", name, values)
				}
				for _, v := range values {
					if strings.Contains(v, token) {
						t.Errorf("asset hop header %s carries the token", name)
					}
				}
			}
		})
	}
}

// TestRequestError_AFailedProxyIsNamedByItsReason pins that a proxy failure
// reads as its fixed reason and never the proxy's address.
func TestRequestError_AFailedProxyIsNamedByItsReason(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := &url.URL{Scheme: "http", Host: ln.Addr().String()}
	_ = ln.Close()
	leaf := ssrf.SafeTransport(ssrf.WithAllowedPorts(443), ssrf.WithResolver(publicResolver{}),
		ssrf.WithProxy(func(*http.Request) (*url.URL, error) { return dead, nil }))
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://catalog.example.test/tool-catalog.json", http.NoBody)
	resp, err := (&http.Client{Transport: leaf}).Do(req)
	if resp != nil {
		resp.Body.Close()
	}
	got := requestError("fetch catalog", err).Error()
	if want := "fetch catalog failed at the outbound proxy: " + ssrf.ProxyDialFailed.String(); got != want {
		t.Errorf("requestError = %q, want %q", got, want)
	}
	if strings.Contains(got, dead.Hostname()) {
		t.Errorf("requestError = %q names the proxy's address", got)
	}
}

// publicResolver answers every name with one public address, so a test
// reaches a proxy for a name that has no DNS answer.
type publicResolver struct{}

func (publicResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
}

// TestRequestError_OtherSchemeIsARefusal pins how a fetch to a scheme other
// than http or https reads: the URL policy's refusal, which no retry clears,
// never an upstream failure.
func TestRequestError_OtherSchemeIsARefusal(t *testing.T) {
	client := newEngineClient(nil, nil, slog.New(slog.DiscardHandler))
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "ftp://example.com/tool.tar.gz", http.NoBody)
	resp, err := client.Do(req)
	if resp != nil {
		resp.Body.Close()
	}
	got := requestError("download", err)
	if want := "download refused: " + ssrf.KindBadScheme.String(); got.Error() != want {
		t.Errorf("requestError = %q, want %q", got, want)
	}
	if errors.Is(got, ErrUpstream) || errors.Is(got, ErrUpstreamRefused) {
		t.Errorf("requestError = %v, want no upstream mark", got)
	}
}
