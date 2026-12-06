//go:build linux

package pin

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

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
				w.Header().Set("Location", "http://"+marker+"@"+closedHost+"/"+marker+"?sig="+marker)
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
			err := httpFetch(t.Context(), weburl.New(srv.URL+"/a.zip"), io.Discard)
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
	err := httpFetch(t.Context(), weburl.New(srv.URL+"/a.zip"), io.Discard)
	if err == nil || err.Error() != "reading the archive body failed: reset" {
		t.Errorf("error = %v, want the fixed reset class with no address", err)
	}
	if !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("errors.Is(%v, ECONNRESET) = false, want the cause kept behind the text", err)
	}
}
