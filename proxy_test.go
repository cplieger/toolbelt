package toolbelt

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/ssrf/v2"
)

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
	const want = "fetch catalog failed. The app could not work out which proxy to use"
	if final := waitJob(t, e, jv.ID); final.State != JobFailed || final.Error != want {
		t.Errorf("refresh = %s %q, want failed with %q", final.State, final.Error, want)
	}
	deliverEveryView(e)
	if got := logs.String(); !strings.Contains(got, "ssrf.proxy.failed") || strings.Contains(got, "S3cretPW") {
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
	client := newEngineClient(nil, slog.New(slog.NewTextHandler(&logs, nil)))
	first, _ := http.NewRequest(http.MethodGet, "https://github.com/o/r/releases/download/v1/a.zip", http.NoBody)
	hop, _ := http.NewRequest(http.MethodGet, "http://example.com/a.zip", http.NoBody)
	if err := client.CheckRedirect(hop, []*http.Request{first}); err == nil {
		t.Fatal("CheckRedirect admitted an http:// hop")
	}
	if !strings.Contains(logs.String(), "ssrf.redirect.blocked") {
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

// TestEngineClient_RedirectHopsAreJudged drives a release download through
// the production client's redirect policy: the asset host's hop carries no
// Referer, and a hop the policy refuses is never sent.
func TestEngineClient_RedirectHopsAreJudged(t *testing.T) {
	const asset = "https://github.com/o/r/releases/download/v1.0.0/r.tar.gz"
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
			client := engineClientOver(rec, ssrf.NewURLPolicy())
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, asset, http.NoBody)
			resp, err := client.Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if len(rec.sent) == 0 || rec.sent[0].url != asset {
				t.Fatalf("the first request was not the download: %d requests", len(rec.sent))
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
				t.Fatalf("requests sent = %d, want the download and then %s", len(rec.sent), tc.location)
			}
			for name, values := range rec.sent[1].header {
				if strings.EqualFold(name, "Referer") {
					t.Errorf("asset hop header %s = %q, want no Referer header", name, values)
				}
			}
		})
	}
}

// A sentence stands in the log only where the cause is known, since the job's entry says
// more than "the cause is not known".
func TestLoggedCall(t *testing.T) {
	for name, tc := range map[string]struct {
		err             error
		cause, sentence string
	}{
		"a page that is not there": {err: requestError("download", &httpclient.StatusError{Code: http.StatusNotFound}), sentence: "The server does not have what was asked for"},
		"nobody answers":           {err: fmt.Errorf("x: %w", requestError("download", syscall.ECONNREFUSED)), cause: "refused", sentence: "Nothing answers at the server's address and port"},
		"an answer names nothing":  {err: noVersion("crate", "x")},
		"no call at all":           {err: errors.New("/srv/tools is full")},
	} {
		t.Run(name, func(t *testing.T) {
			if cause, sentence := loggedCall(tc.err); cause != tc.cause || sentence != tc.sentence {
				t.Errorf("loggedCall(%v) = %q, %q, want %q, %q", tc.err, cause, sentence, tc.cause, tc.sentence)
			}
		})
	}
}

func TestConfigProxy_AFailedProxyIsNamedByItsReason(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	var log lockedBuffer
	dir := t.TempDir()
	e, err := New(&Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"),
		Logger:  slog.New(slog.NewTextHandler(&log, nil)),
		Refresh: &CatalogRefresh{URL: "https://1.1.1.1/tool-catalog.json"},
		Proxy:   func(*http.Request) (*url.URL, error) { return proxyURL, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	jv, err := e.RefreshCatalog()
	if err != nil {
		t.Fatalf("RefreshCatalog: %v", err)
	}
	const want = "fetch catalog failed. The proxy refused to connect to the server"
	if final := waitJob(t, e, jv.ID); final.State != JobFailed || final.Error != want {
		t.Errorf("refresh = %s %q, want failed with %q", final.State, final.Error, want)
	}
	wantLogged(t, &log, `kind=catalog-refresh reason="The proxy refused to connect to the server" cause=proxy_refused`)
}

// TestRequestError_OtherSchemeIsARefusal pins how a fetch to a scheme other
// than http or https reads: the URL policy's refusal, which no retry clears,
// never an upstream failure.
func TestRequestError_OtherSchemeIsARefusal(t *testing.T) {
	client := newEngineClient(nil, slog.New(slog.DiscardHandler))
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "ftp://example.com/tool.tar.gz", http.NoBody)
	resp, err := client.Do(req)
	if resp != nil {
		resp.Body.Close()
	}
	got := requestError("download", err)
	if want := "download failed. The address uses a protocol that is not allowed"; got.Error() != want {
		t.Errorf("requestError = %q, want %q", got, want)
	}
	if errors.Is(got, ErrUpstream) || errors.Is(got, ErrUpstreamRefused) {
		t.Errorf("requestError = %v, want no upstream mark", got)
	}
}
