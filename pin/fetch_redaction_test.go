//go:build linux

package pin

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// TestHTTPFetchErrorsOmitRedirectAndReason keeps what a server answers out
// of a failed fetch's error: a malformed redirect Location, a redirect target
// that cannot be reached and a reason phrase can each quote a credential, so
// the error names only the failure's class or the status code.
func TestHTTPFetchErrorsOmitRedirectAndReason(t *testing.T) {
	const marker = "ghp_MARKER123"
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedHost := strings.TrimPrefix(closed.URL, "http://")
	closed.Close()
	tests := map[string]struct {
		handler http.HandlerFunc
		want    string
		cause   error
	}{
		"malformed redirect": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "https://x.example:"+marker+"/a.zip")
				w.WriteHeader(http.StatusFound)
			},
			want: "failed at a redirect",
		},
		"redirect to an unreachable host": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "https://"+marker+"@"+closedHost+"/"+marker+"?sig="+marker)
				w.WriteHeader(http.StatusFound)
			},
			want:  "fetching the archive failed: refused",
			cause: syscall.ECONNREFUSED,
		},
		"status with a reason phrase": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				conn, buf, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				_, _ = buf.WriteString("HTTP/1.1 403 " + marker + "\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
				_ = buf.Flush()
			},
			want: "unexpected status 403",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			err := httpFetch(t.Context(), weburl.New(srv.URL+"/a.zip"), io.Discard, nil)
			if err == nil {
				t.Fatal("httpFetch succeeded")
			}
			if strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want one naming %q and no part of the server's answer", err, tc.want)
			}
			if tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Errorf("errors.Is(%v, %v) = false, want the cause kept behind the text", err, tc.cause)
			}
		})
	}
}

// TestHTTPFetchBodyFailureOmitsTheCause keeps a body read failure to its
// class: the reset a server's early close causes is named, and its text,
// which carries both socket addresses, is not.
func TestHTTPFetchBodyFailureOmitsTheCause(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\npartial")
		_ = buf.Flush()
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		_ = conn.Close()
	}))
	defer srv.Close()
	err := httpFetch(t.Context(), weburl.New(srv.URL+"/a.zip"), io.Discard, nil)
	if err == nil || err.Error() != "reading the archive body failed: reset" {
		t.Errorf("error = %v, want the fixed reset class with no address", err)
	}
	if !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("errors.Is(%v, ECONNRESET) = false, want the cause kept behind the text", err)
	}
}

// trustTLS makes httpFetch trust srv's certificate, which every httptest
// TLS server shares.
func trustTLS(t *testing.T, srv *httptest.Server) {
	t.Helper()
	fetchTLSConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	t.Cleanup(func() { fetchTLSConfig = nil })
}

// TestHTTPFetchRedirectMustBeHTTPS refuses a redirect that leaves https.
func TestHTTPFetchRedirectMustBeHTTPS(t *testing.T) {
	const marker = "ghp_MARKER123"
	fetched := false
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { fetched = true }))
	defer plain.Close()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", plain.URL+"/"+marker)
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	trustTLS(t, srv)
	err := httpFetch(t.Context(), weburl.New(srv.URL+"/a.zip"), io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), "failed at a redirect") || strings.Contains(err.Error(), marker) {
		t.Errorf("error = %v, want a refused redirect naming no part of it", err)
	}
	if fetched {
		t.Error("the plain http redirect target was requested")
	}
}

// TestHTTPFetchCrossOriginRedirectSendsNoReferer follows an https redirect to
// another origin, which must not learn the pinned URL's path or query.
func TestHTTPFetchCrossOriginRedirectSendsNoReferer(t *testing.T) {
	const marker = "ghp_MARKER123"
	var referer []string
	mirror := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		referer = r.Header.Values("Referer")
		_, _ = io.WriteString(w, "archive")
	}))
	defer mirror.Close()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", mirror.URL+"/a.zip")
		w.WriteHeader(http.StatusFound)
	}))
	defer origin.Close()
	trustTLS(t, origin)
	var got strings.Builder
	if err := httpFetch(t.Context(), weburl.New(origin.URL+"/"+marker+"/a.zip?sig="+marker), &got, nil); err != nil {
		t.Fatalf("httpFetch = %v, want the redirect followed", err)
	}
	if got.String() != "archive" {
		t.Errorf("body = %q, want the mirror's archive", got.String())
	}
	if len(referer) != 0 {
		t.Errorf("mirror saw Referer %q, want none", referer)
	}
}

// TestHTTPFetchStalledRedirectBodyTimesOut: net/http drains a redirect's
// body before following or refusing it, so a stalled one must still end the
// fetch within requestWindow.
func TestHTTPFetchStalledRedirectBodyTimesOut(t *testing.T) {
	restore := requestWindow
	requestWindow = 200 * time.Millisecond
	t.Cleanup(func() { requestWindow = restore })
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer target.Close()
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer plain.Close()
	for name, location := range map[string]string{"accepted": target.URL, "refused": plain.URL} {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", location+"/a.zip")
				w.WriteHeader(http.StatusFound)
				_, _ = io.WriteString(w, "partial")
				w.(http.Flusher).Flush()
				<-release
			}))
			defer srv.Close()
			defer close(release)
			trustTLS(t, srv)
			start := time.Now()
			err := httpFetch(t.Context(), weburl.New(srv.URL+"/a.zip"), io.Discard, nil)
			if err == nil || !strings.Contains(err.Error(), "no response within") {
				t.Errorf("error = %v, want the request window's timeout", err)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("httpFetch took %v on a stalled redirect body", d)
			}
		})
	}
}

// TestHTTPFetchNonOKDoesNotWaitForTheBody: an error status whose body
// stalls fails at once instead of holding the caller.
func TestHTTPFetchNonOKDoesNotWaitForTheBody(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		<-release
	}))
	defer srv.Close()
	defer close(release)
	start := time.Now()
	err := httpFetch(t.Context(), weburl.New(srv.URL+"/a.zip"), io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), "unexpected status 500") {
		t.Errorf("error = %v, want the status", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("httpFetch took %v on a stalled error body", d)
	}
}

// TestConfigProxy_ReachesTheArchiveFetch pins that Config.Proxy is the proxy
// the manager's archive download asks, and that neither the func's error
// nor a proxy's CONNECT answer puts the proxy password into the fetch error.
func TestConfigProxy_ReachesTheArchiveFetch(t *testing.T) {
	const canary = "S3cretProxyPW"
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	connects := make(chan string, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			n, _ := c.Read(buf)
			line, _, _ := strings.Cut(string(buf[:n]), "\r\n")
			connects <- line
			_, _ = io.WriteString(c, "HTTP/1.1 407 Denied "+canary+"\r\nContent-Length: 0\r\n\r\n")
			_ = c.Close()
		}
	}()
	proxyURL := &url.URL{Scheme: "http", User: url.UserPassword("user", canary), Host: ln.Addr().String()}
	for name, proxy := range map[string]func(*http.Request) (*url.URL, error){
		"func error":     func(*http.Request) (*url.URL, error) { return nil, errors.New("proxy refused " + proxyURL.String()) },
		"407 from proxy": func(*http.Request) (*url.URL, error) { return proxyURL, nil },
	} {
		t.Run(name, func(t *testing.T) {
			var asked []string
			env := newFakeEnv(t)
			m, err := New(env.config(func(c *Config) {
				c.Proxy = func(r *http.Request) (*url.URL, error) {
					asked = append(asked, r.URL.Host)
					return proxy(r)
				}
			}))
			if err != nil {
				t.Fatal(err)
			}
			err = m.fetch(t.Context(), weburl.New("https://archive.example.test/a.zip"), io.Discard)
			if err == nil {
				t.Fatal("fetch through a refusing proxy succeeded")
			}
			for e := err; e != nil; e = errors.Unwrap(e) {
				for _, text := range []string{e.Error(), fmt.Sprintf("%+v", e), fmt.Sprintf("%#v", e)} {
					if strings.Contains(text, canary) || strings.Contains(text, "user:") {
						t.Errorf("fetch error chain holds a proxy credential at %T", e)
					}
				}
			}
			if len(asked) == 0 || asked[0] != "archive.example.test" {
				t.Errorf("proxy asked for %q, want the archive host", asked)
			}
			if name == "407 from proxy" {
				select {
				case line := <-connects:
					if line != "CONNECT archive.example.test:443 HTTP/1.1" {
						t.Errorf("proxy got %q, want the CONNECT for the archive host", line)
					}
				default:
					t.Error("the fetch never reached the proxy")
				}
			}
		})
	}
}

// TestConfigProxy_ADeadProxyIsNamed pins that a proxy which refuses the
// connection reads as the proxy failing, not the archive host.
func TestConfigProxy_ADeadProxyIsNamed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := &url.URL{Scheme: "http", Host: ln.Addr().String()}
	_ = ln.Close()
	env := newFakeEnv(t)
	m, err := New(env.config(func(c *Config) {
		c.Proxy = func(*http.Request) (*url.URL, error) { return dead, nil }
	}))
	if err != nil {
		t.Fatal(err)
	}
	const want = "fetching the archive failed at the proxy: refused"
	if err := m.fetch(t.Context(), weburl.New("https://archive.example.test/a.zip"), io.Discard); err == nil || err.Error() != want {
		t.Errorf("fetch through a dead proxy = %v, want %q", err, want)
	}
}
