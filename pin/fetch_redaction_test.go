//go:build linux

package pin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/ssrf/v2"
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
			admitLoopback(t, srv.URL, closed.URL)
			err := httpFetch(t.Context(), weburl.New(srv.URL+"/a.zip"), io.Discard, nil, nil)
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
	admitLoopback(t, srv.URL)
	err := httpFetch(t.Context(), weburl.New(srv.URL+"/a.zip"), io.Discard, nil, nil)
	if err == nil || err.Error() != "reading the archive body failed: reset" {
		t.Errorf("error = %v, want the fixed reset class with no address", err)
	}
	if !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("errors.Is(%v, ECONNRESET) = false, want the cause kept behind the text", err)
	}
}

// admitLoopback lets httpFetch reach the test servers at urls, whose loopback
// address and ports production's address check refuses.
func admitLoopback(t *testing.T, urls ...string) {
	t.Helper()
	ports := []uint16{443}
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		p, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil {
			t.Fatal(err)
		}
		ports = append(ports, uint16(p))
	}
	fetchTestOptions = []ssrf.TransportOption{
		ssrf.WithAddressPolicy(func(a netip.Addr) bool { return a.IsLoopback() }),
		ssrf.WithAllowedPorts(ports...),
	}
	t.Cleanup(func() { fetchTestOptions = nil })
}

// resolveTo makes httpFetch resolve every host to addr, so a test reaches a
// proxy with a name that has no DNS answer.
func resolveTo(t *testing.T, addr netip.Addr) {
	t.Helper()
	fetchTestOptions = []ssrf.TransportOption{ssrf.WithResolver(staticResolver{addr})}
	t.Cleanup(func() { fetchTestOptions = nil })
}

type staticResolver struct{ addr netip.Addr }

func (r staticResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{r.addr}, nil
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
	admitLoopback(t, srv.URL, plain.URL)
	err := httpFetch(t.Context(), weburl.New(srv.URL+"/a.zip"), io.Discard, nil, nil)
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
	admitLoopback(t, origin.URL, mirror.URL)
	var got strings.Builder
	if err := httpFetch(t.Context(), weburl.New(origin.URL+"/"+marker+"/a.zip?sig="+marker), &got, nil, nil); err != nil {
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
			admitLoopback(t, srv.URL, target.URL, plain.URL)
			start := time.Now()
			err := httpFetch(t.Context(), weburl.New(srv.URL+"/a.zip"), io.Discard, nil, nil)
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
	admitLoopback(t, srv.URL)
	start := time.Now()
	err := httpFetch(t.Context(), weburl.New(srv.URL+"/a.zip"), io.Discard, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "unexpected status 500") {
		t.Errorf("error = %v, want the status", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("httpFetch took %v on a stalled error body", d)
	}
}

// TestConfigProxy_ReachesTheArchiveFetch pins that Config.Proxy is the proxy
// the manager's archive download asks, that the proxy gets a CONNECT to the
// checked address and not the name, and that neither the func's error nor a
// proxy's CONNECT answer puts the proxy password into the fetch error.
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
			resolveTo(t, publicAddr)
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
			if len(asked) == 0 || asked[0] != "archive.example.test:443" {
				t.Errorf("proxy asked for %q, want the archive host", asked)
			}
			if name == "407 from proxy" {
				select {
				case line := <-connects:
					if want := "CONNECT " + publicAddr.String() + ":443 HTTP/1.1"; line != want {
						t.Errorf("proxy got %q, want %q, the checked address", line, want)
					}
				default:
					t.Error("the fetch never reached the proxy")
				}
			}
		})
	}
}

// publicAddr is a public address the tests resolve archive hosts to; no
// connection to it is made, since every test proxy refuses the CONNECT.
var publicAddr = netip.MustParseAddr("1.1.1.1")

// TestConfigProxy_ADeadProxyIsNamed pins that a proxy which refuses the
// connection reads as the proxy failing, by its address, not the archive host.
func TestConfigProxy_ADeadProxyIsNamed(t *testing.T) {
	resolveTo(t, publicAddr)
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
	want := "fetching the archive failed: ssrf proxy " + dead.Host + ": dial_failed"
	if err := m.fetch(t.Context(), weburl.New("https://archive.example.test/a.zip"), io.Discard); err == nil || err.Error() != want {
		t.Errorf("fetch through a dead proxy = %v, want %q", err, want)
	}
}

// TestHTTPFetchRefusesAPrivateAddress pins pin's address check: an archive
// host that resolves to a private address, a port other than 443, a loopback
// server, and a redirect to a private answer or another port are each refused
// before the request is sent there, naming the configured host and the reason.
func TestHTTPFetchRefusesAPrivateAddress(t *testing.T) {
	var reached bool
	inner := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer inner.Close()
	t.Run("a private answer for the host", func(t *testing.T) {
		resolveTo(t, netip.MustParseAddr("192.168.1.10"))
		const want = "fetching the archive from archive.example.test refused: non_public_ip"
		if err := httpFetch(t.Context(), weburl.New("https://archive.example.test/a.zip"), io.Discard, nil, nil); err == nil || err.Error() != want {
			t.Errorf("httpFetch = %v, want %q", err, want)
		}
	})
	t.Run("another port", func(t *testing.T) {
		const want = "fetching the archive from archive.example.test refused: bad_port"
		if err := httpFetch(t.Context(), weburl.New("https://archive.example.test:8443/a.zip"), io.Discard, nil, nil); err == nil || err.Error() != want {
			t.Errorf("httpFetch = %v, want %q", err, want)
		}
	})
	t.Run("the loopback server itself", func(t *testing.T) {
		trustTLS(t, inner)
		// Its port is admitted, so only the address policy can refuse it.
		port := netip.MustParseAddrPort(strings.TrimPrefix(inner.URL, "https://")).Port()
		fetchTestOptions = []ssrf.TransportOption{ssrf.WithAllowedPorts(port)}
		t.Cleanup(func() { fetchTestOptions = nil })
		const want = "fetching the archive from 127.0.0.1 refused: non_public_ip"
		if err := httpFetch(t.Context(), weburl.New(inner.URL+"/a.zip"), io.Discard, nil, nil); err == nil || err.Error() != want {
			t.Errorf("httpFetch = %v, want %q", err, want)
		}
	})
	t.Run("a host with no DNS answer", func(t *testing.T) {
		fetchTestOptions = []ssrf.TransportOption{ssrf.WithResolver(nameResolver{})}
		t.Cleanup(func() { fetchTestOptions = nil })
		const want = "fetching the archive from archive.example.test failed: dns_failed"
		if err := httpFetch(t.Context(), weburl.New("https://archive.example.test/a.zip"), io.Discard, nil, nil); err == nil || err.Error() != want {
			t.Errorf("httpFetch = %v, want %q", err, want)
		}
	})
	for name, tc := range map[string]struct{ location, want string }{
		// The test's own address policy reports its refusal as policy_denied;
		// production's default policy says non_public_ip.
		"a redirect to a private answer": {"https://private.example.test/a.zip", "policy_denied"},
		"a redirect to another port":     {"https://public.example.test:8443/a.zip", "bad_port"},
	} {
		t.Run(name, func(t *testing.T) {
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", tc.location)
				w.WriteHeader(http.StatusFound)
			}))
			defer origin.Close()
			trustTLS(t, origin)
			// The test certificate names example.com, not the test's host names.
			fetchTLSConfig = fetchTLSConfig.Clone()
			fetchTLSConfig.ServerName = "example.com"
			originAddr := netip.MustParseAddrPort(strings.TrimPrefix(origin.URL, "https://"))
			fetchTestOptions = []ssrf.TransportOption{
				ssrf.WithResolver(nameResolver{
					"origin.example.test":  originAddr.Addr(),
					"private.example.test": netip.MustParseAddr("10.1.2.3"),
					"public.example.test":  publicAddr,
				}),
				ssrf.WithAddressPolicy(func(a netip.Addr) bool { return a.IsLoopback() || a == publicAddr }),
				ssrf.WithAllowedPorts(443, originAddr.Port()),
			}
			t.Cleanup(func() { fetchTestOptions = nil })
			raw := fmt.Sprintf("https://origin.example.test:%d/a.zip", originAddr.Port())
			want := "fetching the archive from origin.example.test refused: " + tc.want
			if err := httpFetch(t.Context(), weburl.New(raw), io.Discard, nil, nil); err == nil || err.Error() != want {
				t.Errorf("httpFetch = %v, want %q", err, want)
			}
		})
	}
	if reached {
		t.Error("a refused fetch reached the server")
	}
}

// nameResolver answers each name it holds with its address, and refuses the
// rest.
type nameResolver map[string]netip.Addr

func (r nameResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if a, ok := r[host]; ok {
		return []netip.Addr{a}, nil
	}
	return nil, errors.New("no such host")
}
