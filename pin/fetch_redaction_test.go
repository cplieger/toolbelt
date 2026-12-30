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
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/httpclient/v2"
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
	closedAddr := netip.MustParseAddrPort(strings.TrimPrefix(closed.URL, "http://"))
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
			want: "fetching the archive failed at a redirect. The server points to an address that is not valid",
		},
		"redirect to an unreachable host": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				// A name, so the redirect check passes it and the dial fails.
				w.Header().Set("Location", fmt.Sprintf("https://%s@gone.example.test:%d/%s?sig=%s", marker, closedAddr.Port(), marker, marker))
				w.WriteHeader(http.StatusFound)
			},
			want:  "fetching the archive failed at a redirect. Nothing answers at the server's address and port",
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
			want: "fetching the archive: HTTP 403. The server does not allow this",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			admitLoopback(t, srv.URL, closed.URL)
			fetchTestOptions = append(fetchTestOptions, ssrf.WithResolver(nameResolver{"gone.example.test": closedAddr.Addr()}))
			err := httpFetch(t.Context(), weburl.New(srv.URL+"/a.zip"), io.Discard, nil, nil)
			if err == nil {
				t.Fatal("httpFetch succeeded")
			}
			if err.Error() != tc.want {
				t.Errorf("error = %q, want %q, which names no part of the server's answer", err, tc.want)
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
	if err == nil || err.Error() != "reading the archive body failed. The connection ended before the answer was complete" {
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

// asName is the base URL of the TLS test server srv under name, which
// serveAs makes httpFetch resolve to srv.
func asName(name string, srv *httptest.Server) string {
	return fmt.Sprintf("https://%s:%d", name, netip.MustParseAddrPort(strings.TrimPrefix(srv.URL, "https://")).Port())
}

// serveAs makes httpFetch reach each TLS test server under its name, as it
// would a public host: the name resolves to the server's loopback address,
// whose address and port it admits, and the server's certificate is
// trusted for every name.
func serveAs(t *testing.T, servers map[string]*httptest.Server) {
	t.Helper()
	names := nameResolver{}
	ports := []uint16{443}
	var last *httptest.Server
	for name, srv := range servers {
		ap := netip.MustParseAddrPort(strings.TrimPrefix(srv.URL, "https://"))
		names[name] = ap.Addr()
		ports = append(ports, ap.Port())
		last = srv
	}
	trustTLS(t, last)
	// Every httptest TLS server shares one certificate, which names
	// example.com, not the test's host names.
	fetchTLSConfig = fetchTLSConfig.Clone()
	fetchTLSConfig.ServerName = "example.com"
	fetchTestOptions = []ssrf.TransportOption{
		ssrf.WithResolver(names),
		ssrf.WithAddressPolicy(func(a netip.Addr) bool { return a.IsLoopback() }),
		ssrf.WithAllowedPorts(ports...),
	}
	t.Cleanup(func() { fetchTestOptions = nil })
}

// TestHTTPFetchRedirectMustBeHTTPS refuses a redirect that leaves https.
func TestHTTPFetchRedirectMustBeHTTPS(t *testing.T) {
	const marker = "ghp_MARKER123"
	fetched := false
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { fetched = true }))
	defer plain.Close()
	plainAddr := netip.MustParseAddrPort(strings.TrimPrefix(plain.URL, "http://"))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// A name, so only the scheme can refuse the hop.
		w.Header().Set("Location", fmt.Sprintf("http://plain.example.test:%d/%s", plainAddr.Port(), marker))
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	trustTLS(t, srv)
	admitLoopback(t, srv.URL, plain.URL)
	fetchTestOptions = append(fetchTestOptions, ssrf.WithResolver(nameResolver{"plain.example.test": plainAddr.Addr()}))
	err := httpFetch(t.Context(), weburl.New(srv.URL+"/a.zip"), io.Discard, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "failed at a redirect") || strings.Contains(err.Error(), marker) {
		t.Errorf("error = %v, want a refused redirect naming no part of it", err)
	}
	if fetched {
		t.Error("the plain http redirect target was requested")
	}
}

// TestHTTPFetchCrossOriginRedirectSendsNoReferer follows GitHub's own
// release redirect, github.com to objects.githubusercontent.com, and the
// second host must not learn the pinned URL's path or query.
func TestHTTPFetchCrossOriginRedirectSendsNoReferer(t *testing.T) {
	const marker = "ghp_MARKER123"
	var referer []string
	mirror := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		referer = r.Header.Values("Referer")
		_, _ = io.WriteString(w, "archive")
	}))
	defer mirror.Close()
	location := asName("objects.githubusercontent.com", mirror) + "/a.zip"
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusFound)
	}))
	defer origin.Close()
	serveAs(t, map[string]*httptest.Server{"github.com": origin, "objects.githubusercontent.com": mirror})
	var got strings.Builder
	if err := httpFetch(t.Context(), weburl.New(asName("github.com", origin)+"/"+marker+"/a.zip?sig="+marker), &got, nil, nil); err != nil {
		t.Fatalf("httpFetch = %v, want the redirect followed", err)
	}
	if got.String() != "archive" {
		t.Errorf("body = %q, want the mirror's archive", got.String())
	}
	if len(referer) != 0 {
		t.Errorf("mirror saw Referer %q, want none", referer)
	}
}

// TestHTTPFetchRefusesARedirectToALocalHost refuses, at the redirect, a
// Location that names a loopback or private address or localhost as written,
// before any request goes there, and the error names no part of the
// Location. The dial admits the loopback server under its address and as
// localhost, so only the redirect check can refuse those two; the dial
// would refuse 10.1.2.3 too, with an error that names the reason.
func TestHTTPFetchRefusesARedirectToALocalHost(t *testing.T) {
	const marker = "ghp_MARKER123"
	var reached bool
	inner := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer inner.Close()
	port := netip.MustParseAddrPort(strings.TrimPrefix(inner.URL, "https://")).Port()
	for name, location := range map[string]string{
		"127.0.0.1": fmt.Sprintf("https://127.0.0.1:%d/%s/a.zip", port, marker),
		"localhost": fmt.Sprintf("https://localhost:%d/%s/a.zip", port, marker),
		"10.1.2.3":  "https://10.1.2.3/" + marker + "/a.zip",
	} {
		t.Run(name, func(t *testing.T) {
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", location)
				w.WriteHeader(http.StatusFound)
			}))
			defer origin.Close()
			serveAs(t, map[string]*httptest.Server{"github.com": origin, "localhost": inner})
			const want = "fetching the archive failed at a redirect. The address "
			err := httpFetch(t.Context(), weburl.New(asName("github.com", origin)+"/a.zip"), io.Discard, nil, nil)
			if err == nil || !strings.HasPrefix(err.Error(), want) || strings.Contains(err.Error(), marker) {
				t.Errorf("httpFetch = %v, want %q and why, without the address", err, want)
			}
		})
	}
	if reached {
		t.Error("a refused redirect reached its target")
	}
}

// TestHTTPFetchStalledRedirectBodyTimesOut: net/http drains a redirect's
// body before following or refusing it, so a stalled one must still end the
// fetch within requestWindow.
func TestHTTPFetchStalledRedirectBodyTimesOut(t *testing.T) {
	restore := requestWindow
	requestWindow = 200 * time.Millisecond
	t.Cleanup(func() { requestWindow = restore })
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer plain.Close()
	// net/http asks the redirect check first and drains the body after
	// either verdict, so the stall ends the fetch before an accepted hop is
	// dialed. The accepted Location is a name the redirect check passes.
	for name, location := range map[string]string{"accepted": "https://archive.example.test", "refused": plain.URL} {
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
			admitLoopback(t, srv.URL, plain.URL)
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
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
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

func TestConfigProxy_ADeadProxyReadsAsItsReason(t *testing.T) {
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
	const want = "fetching the archive failed. The proxy could not be reached"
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
		const want = "fetching the archive from archive.example.test failed. The address is not public, and only public ones are allowed"
		if err := httpFetch(t.Context(), weburl.New("https://archive.example.test/a.zip"), io.Discard, nil, nil); err == nil || err.Error() != want {
			t.Errorf("httpFetch = %v, want %q", err, want)
		}
	})
	t.Run("another port", func(t *testing.T) {
		const want = "fetching the archive from archive.example.test failed. The address uses a port that is not allowed"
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
		const want = "fetching the archive from 127.0.0.1 failed. The address is not public, and only public ones are allowed"
		if err := httpFetch(t.Context(), weburl.New(inner.URL+"/a.zip"), io.Discard, nil, nil); err == nil || err.Error() != want {
			t.Errorf("httpFetch = %v, want %q", err, want)
		}
	})
	t.Run("a host with no DNS answer", func(t *testing.T) {
		fetchTestOptions = []ssrf.TransportOption{ssrf.WithResolver(nameResolver{})}
		t.Cleanup(func() { fetchTestOptions = nil })
		const want = "fetching the archive from archive.example.test failed. The server's name could not be looked up"
		if err := httpFetch(t.Context(), weburl.New("https://archive.example.test/a.zip"), io.Discard, nil, nil); err == nil || err.Error() != want {
			t.Errorf("httpFetch = %v, want %q", err, want)
		}
	})
	for name, tc := range map[string]struct{ location, want string }{
		// The test's own address policy has a sentence of its own; production's
		// default policy says that the address is not public.
		"a redirect to a private answer": {"https://private.example.test/a.zip", "The address leads to a place that is not allowed"},
		"a redirect to another port":     {"https://public.example.test:8443/a.zip", "The address uses a port that is not allowed"},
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
			want := "fetching the archive failed at a redirect. " + tc.want
			if err := httpFetch(t.Context(), weburl.New(raw), io.Discard, nil, nil); err == nil || err.Error() != want {
				t.Errorf("httpFetch = %v, want %q", err, want)
			}
		})
	}
	if reached {
		t.Error("a refused fetch reached the server")
	}
}

// nameResolver answers each name it holds with its address and a literal
// address with itself, as the system resolver does, and refuses the rest.
type nameResolver map[string]netip.Addr

func (r nameResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{a}, nil
	}
	if a, ok := r[host]; ok {
		return []netip.Addr{a}, nil
	}
	return nil, errors.New("no such host")
}

// A search of the log for a word such as refused still finds a failed fetch,
// behind whatever the install wraps around it.
func TestFailedFetch_HasTheWordForItsCause(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want []any
	}{
		"a refused address": {fetchFailure("x", &ssrf.Error{Kind: ssrf.KindNonPublicIP}), []any{"reason", "install: x", "cause", "non_public_ip"}},
		"a dead proxy":      {fetchFailure("x", &ssrf.ProxyError{Reason: ssrf.ProxyDialFailed}), []any{"reason", "install: x", "cause", "proxy_dial_failed"}},
		"a refused dial":    {fetchFailure("x", syscall.ECONNREFUSED), []any{"reason", "install: x", "cause", "refused"}},
		"a status":          {fetchFailure("x", &httpclient.StatusError{Code: http.StatusNotFound}), []any{"reason", "install: x"}},
		"no fetch":          {errors.New("x"), []any{"reason", "install: x"}},
	} {
		if got := failedFetch(fmt.Errorf("install: %w", tc.err)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: failedFetch = %v, want %v", name, got, tc.want)
		}
	}
}
