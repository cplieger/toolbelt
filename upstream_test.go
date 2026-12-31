package toolbelt

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/ssrf/v2"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

func TestErrUpstream_MarksWhatTheUpstreamCaused(t *testing.T) {
	if err := requestError("x", errors.New("dial failed")); !errors.Is(err, ErrUpstream) {
		t.Errorf("requestError(dial failure) = %v, want ErrUpstream", err)
	}
	_, unparsable := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://registry.example/SECRET\x7f", http.NoBody)
	if got := requestError("download", unparsable).Error(); got != "download: the URL does not parse" {
		t.Errorf("requestError(a URL that does not parse) = %q, want %q", got, "download: the URL does not parse")
	}
	if got := requestError("x", &ssrf.Error{Kind: ssrf.KindDNSFailed}).Error(); got != "x failed. The server's name could not be looked up" {
		t.Errorf("requestError(failed lookup) = %q, want %q", got, "x failed. The server's name could not be looked up")
	}
	if err := requestError("x", context.Canceled); errors.Is(err, ErrUpstream) {
		t.Errorf("requestError(canceled) = %v, want no ErrUpstream", err)
	}
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"a private destination":                {&ssrf.Error{Kind: ssrf.KindNonPublicIP}, false},
		"a failed lookup":                      {&ssrf.Error{Kind: ssrf.KindDNSFailed}, true},
		"a proxy that is down":                 {&ssrf.ProxyError{Reason: ssrf.ProxyDialFailed}, true},
		"a proxy that says no":                 {&ssrf.ProxyError{Reason: ssrf.ProxyRefused}, false},
		"a rejected login":                     {&ssrf.ProxyError{Reason: ssrf.ProxyAuthRequired}, false},
		"a bad proxy URL":                      {&ssrf.ProxyError{Reason: ssrf.ProxyInvalidURL}, false},
		"a refused proxy scheme":               {&ssrf.ProxyError{Reason: ssrf.ProxySchemeRefused}, false},
		"a failed proxy function":              {&ssrf.ProxyError{Reason: ssrf.ProxyFuncFailed}, false},
		"a proxy that closes in its handshake": {&ssrf.ProxyError{Reason: ssrf.ProxyTLSFailed}, true},
		"a proxy that times out":               {&ssrf.ProxyError{Reason: ssrf.ProxyTimeout}, true},
		"a proxy that fails on its side":       {&ssrf.ProxyError{Reason: ssrf.ProxyUnavailable}, true},
		"a proxy that is not a proxy":          {&ssrf.ProxyError{Reason: ssrf.ProxyBadResponse}, false},
		"an untrusted certificate":             {&tls.CertificateVerificationError{Err: errors.New("x509")}, false},
		"a registry's fatal alert":             {&url.Error{Op: "Get", URL: "https://registry.example/", Err: &net.OpError{Op: "remote error", Err: errors.New("tls: handshake failure")}}, false},
		"a registry's plain-HTTP answer":       {&url.Error{Op: "Get", URL: "https://registry.example/", Err: http.ErrSchemeMismatch}, false},
		"a registry's cut handshake":           {&url.Error{Op: "Get", URL: "https://registry.example/", Err: io.ErrUnexpectedEOF}, true},
		"a proxy that closes after an alert":   {errors.Join(&ssrf.ProxyError{Reason: ssrf.ProxyClosed}, &net.OpError{Op: "remote error", Err: errors.New("tls: internal error")}), true},
		"an answer over the cap":               {&http.MaxBytesError{Limit: 1}, false},
		"a URL that does not parse":            {unparsable, false},
		"a Permanent URL that does not parse":  {httpclient.Permanent(unparsable), false},
	} {
		if got := errors.Is(requestError("x", tc.err), ErrUpstream); got != tc.want {
			t.Errorf("requestError(%s) carries ErrUpstream = %v, want %v", name, got, tc.want)
		}
	}
	// The refused set is httpclient.IsRetryableStatus's: RFC 9110 and its
	// siblings settle 501, 505, 506, 508, 510 and 511, and httpclient retries
	// no invalid status of 600 or more.
	for code, want := range map[int]error{
		404: nil, 400: nil, 403: nil, 408: ErrUpstream, 429: ErrUpstream, 500: ErrUpstream, 502: ErrUpstream, 503: ErrUpstream, 599: ErrUpstream,
		501: ErrUpstreamRefused, 505: ErrUpstreamRefused, 506: ErrUpstreamRefused, 508: ErrUpstreamRefused, 510: ErrUpstreamRefused, 511: ErrUpstreamRefused, 600: ErrUpstreamRefused,
	} {
		err := requestError("x", &httpclient.StatusError{Code: code})
		for _, mark := range []error{ErrUpstream, ErrUpstreamRefused} {
			if got := errors.Is(err, mark); got != (mark == want) {
				t.Errorf("requestError(HTTP %d) carries %v = %v, want %v", code, mark, got, mark == want)
			}
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("not json")) }))
	defer srv.Close()
	var out struct{}
	if err := fetchJSON(t.Context(), srv.Client(), nil, "t", weburl.New(srv.URL), 1<<10, &out); !errors.Is(err, ErrUpstream) {
		t.Errorf("fetchJSON(bad answer) = %v, want ErrUpstream", err)
	}
}

// TestErrUpstream_HTTPSProxyHandshake pins that an https proxy which closes
// during its TLS handshake is a failure a retry can clear, and one that
// answers TLS with something that is not TLS is a refusal that repeats.
func TestErrUpstream_HTTPSProxyHandshake(t *testing.T) {
	for name, tc := range map[string]struct {
		serve func(net.Conn)
		want  bool
	}{
		"closed in the handshake": {func(c net.Conn) { _ = c.Close() }, true},
		"answered with plain HTTP": {func(c net.Conn) {
			_, _ = c.Read(make([]byte, 1024))
			_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n")
			_ = c.Close()
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					tc.serve(c)
				}
			}()
			proxy := &url.URL{Scheme: "https", Host: ln.Addr().String()}
			client := newEngineClient(func(*http.Request) (*url.URL, error) { return proxy, nil }, nil)
			res, err := client.Get("https://1.1.1.1/")
			if err == nil {
				_ = res.Body.Close()
				t.Fatal("fetch through a failing proxy succeeded")
			}
			if got := errors.Is(requestError("x", err), ErrUpstream); got != tc.want {
				t.Errorf("requestError(%v) carries ErrUpstream = %v, want %v", err, got, tc.want)
			}
		})
	}
}

// TestErrUpstream_ProxyAnswers pins how an http proxy's answer classifies,
// through the engine's own client to an IP literal so no DNS is involved: a
// proxy that is down or answers 503 is a failure a retry can clear, and one
// that answers 403, or a 5xx no retry changes, is a refusal.
func TestErrUpstream_ProxyAnswers(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := &url.URL{Scheme: "http", Host: ln.Addr().String()}
	_ = ln.Close()
	for name, tc := range map[string]struct {
		proxy *url.URL
		want  bool
	}{
		"down":        {dead, true},
		"answers 503": {connectAnswering(t, "503 Service Unavailable"), true},
		"answers 403": {connectAnswering(t, "403 Forbidden"), false},
		"answers 501": {connectAnswering(t, "501 Not Implemented"), false},
		"answers 511": {connectAnswering(t, "511 Network Authentication Required"), false},
	} {
		t.Run(name, func(t *testing.T) {
			client := newEngineClient(func(*http.Request) (*url.URL, error) { return tc.proxy, nil }, nil)
			res, err := client.Get("https://1.1.1.1/")
			if err == nil {
				_ = res.Body.Close()
				t.Fatal("fetch through a failing proxy succeeded")
			}
			if _, ok := errors.AsType[*ssrf.ProxyError](err); !ok {
				t.Fatalf("fetch error = %v, want the proxy's failure", err)
			}
			if got := errors.Is(requestError("x", err), ErrUpstream); got != tc.want {
				t.Errorf("requestError(%v) carries ErrUpstream = %v, want %v", err, got, tc.want)
			}
			if errors.Is(requestError("x", err), ErrUpstreamRefused) {
				t.Errorf("requestError(%v) carries ErrUpstreamRefused, want no such mark for a proxy", err)
			}
		})
	}
}

// connectAnswering is an http proxy that answers every CONNECT with status.
func connectAnswering(t *testing.T, status string) *url.URL {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Read(make([]byte, 4096))
			_, _ = io.WriteString(c, "HTTP/1.1 "+status+"\r\nContent-Length: 0\r\n\r\n")
			_ = c.Close()
		}
	}()
	return &url.URL{Scheme: "http", Host: ln.Addr().String()}
}

// silentTransport takes each request and never answers it.
type silentTransport struct{}

func (silentTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// An add gives its lookup less time than a lookup has by itself (httpapi). That the time
// is over is the fault of the side that did not answer, whichever that is.
func TestLatest_ASideThatDoesNotAnswerInTimeIsAtFault(t *testing.T) {
	for _, source := range []string{
		"npm:x", "pip:x", "cargo:x", "go:example.com/x", "release:github/o/r", "release:gitlab/o/r", "aqua:o/r", "aqua:nodejs/node", "aqua:golang/go",
	} {
		t.Run(source, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
				defer cancel()
				began := time.Now()
				v, err := newTestVersionResolver(&http.Client{Transport: silentTransport{}}).Latest(ctx, &Tool{Source: source}, &AquaPackage{Type: aquaTypeGitHubRelease})
				if !errors.Is(err, ErrUpstream) {
					t.Errorf("Latest = %q, %v, want ErrUpstream", v, err)
				}
				if took := time.Since(began); took > 46*time.Second {
					t.Errorf("Latest took %s, want no longer than its caller waits", took)
				}
			})
		})
	}
}
