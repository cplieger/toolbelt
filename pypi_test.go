package toolbelt

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestLatestPyPI_StopsAfterInfo pins that a PyPI answer whose release list
// runs past versionResponseCap still resolves, because info comes first and
// the read stops there.
func TestLatestPyPI_StopsAfterInfo(t *testing.T) {
	releases := `"releases":{"0.1.0":[{"url":"` + strings.Repeat("x", versionResponseCap) + `"}]}`
	for name, tc := range map[string]struct{ doc, want string }{
		"info first, releases past the cap": {`{"info":{"version":"0.17.7"},` + releases + `}`, "0.17.7"},
		"a small document, info last":       {`{"last_serial":1,"info":{"version":"1.2.3"}}`, "1.2.3"},
	} {
		t.Run(name, func(t *testing.T) {
			var asked string
			client := &http.Client{Transport: handlerTransport(func(w http.ResponseWriter, r *http.Request) {
				asked = r.URL.String()
				_, _ = io.WriteString(w, tc.doc)
			})}
			got, err := newVersionResolver(client, forges{}, nil, slog.Default()).latestPyPI(t.Context(), "ruff", false)
			if err != nil || got != tc.want {
				t.Errorf("latestPyPI = %q, %v; want %q", got, err, tc.want)
			}
			if asked != "https://pypi.org/pypi/ruff/json" {
				t.Errorf("asked %q, want PyPI's JSON for ruff", asked)
			}
		})
	}
	t.Run("info past the cap", func(t *testing.T) {
		doc := `{` + releases + `,"info":{"version":"1"}}`
		client := &http.Client{Transport: handlerTransport(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, doc) })}
		_, err := newVersionResolver(client, forges{}, nil, slog.Default()).latestPyPI(t.Context(), "ruff", false)
		if err == nil || !strings.Contains(err.Error(), "no info in the first") || errors.Is(err, ErrUpstream) {
			t.Errorf("latestPyPI = %v, want a size refusal a retry cannot clear", err)
		}
	})
	t.Run("a document that does not decode", func(t *testing.T) {
		attempts := 0
		client := &http.Client{Transport: handlerTransport(func(w http.ResponseWriter, _ *http.Request) {
			attempts++
			_, _ = io.WriteString(w, `{"info":`)
		})}
		_, err := newVersionResolver(client, forges{}, nil, slog.Default()).latestPyPI(t.Context(), "ruff", false)
		if err == nil || !strings.Contains(err.Error(), "response is not the expected JSON") || !errors.Is(err, ErrUpstream) || attempts != 1 {
			t.Errorf("latestPyPI = %v after %d attempts, want one attempt and the decode refusal marked ErrUpstream", err, attempts)
		}
	})
}

// A list that breaks off is an error, never a shorter list: the newest version
// may stand in what is missing.
func TestReadPyPI_RefusesABrokenDocument(t *testing.T) {
	for _, doc := range []string{
		``, `[]`, `null`, `{`, `{"info":[]}`, `{"info":{"version":"1.0"}`,
		`{"info":{"version":"1.0"},"releases":[]}`,
		`{"info":{"version":"1.0"},"releases":{"1.0":[{}],`,
		`{"info":{"version":"1.0"},"releases":{"1.0":[{}]}`,
		`{"info":{"version":"1.0"},"releases":{"1.0":[{}]},2:3}`,
	} {
		if got, err := readPyPI(strings.NewReader(doc), true); err == nil {
			t.Errorf("%s: %+v, want an error", doc, got)
		}
	}
	if got, err := readPyPI(strings.NewReader(`{"info":{"version":"1.0"},"releases":{"1.0":[{}]}}`), true); err != nil || got.latest() != "1.0" {
		t.Errorf("a whole document: %+v, %v; want 1.0", got, err)
	}
}

// TestLatestPyPI_RetriesAsGetBytesDoes pins the lookup's retries and
// classes against the getJSON path: a 429 and a 503 are retried under three
// attempts, a 404 and a reset body are not, and a spent budget is an
// upstream failure naming the host.
func TestLatestPyPI_RetriesAsGetBytesDoes(t *testing.T) {
	for name, tc := range map[string]struct {
		answer   func(w http.ResponseWriter, attempt int)
		attempts int
		want     string
		upstream bool
	}{
		"429 then an answer": {func(w http.ResponseWriter, n int) {
			if n == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = io.WriteString(w, `{"info":{"version":"1.0"}}`)
		}, 2, "", false},
		"503 then an answer": {func(w http.ResponseWriter, n int) {
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, `{"info":{"version":"1.0"}}`)
		}, 2, "", false},
		"503 with Retry-After then an answer": {func(w http.ResponseWriter, n int) {
			if n == 1 {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, `{"info":{"version":"1.0"}}`)
		}, 2, "", false},
		"404": {func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusNotFound) }, 1, "pypi.org request: HTTP 404. The server does not have what was asked for", false},
	} {
		t.Run(name, func(t *testing.T) {
			attempts := 0
			client := &http.Client{Transport: handlerTransport(func(w http.ResponseWriter, _ *http.Request) {
				attempts++
				tc.answer(w, attempts)
			})}
			start := time.Now()
			_, err := newVersionResolver(client, forges{}, nil, slog.Default()).latestPyPI(t.Context(), "ruff", false)
			if strings.Contains(name, "Retry-After") && time.Since(start) < 2*time.Second {
				t.Errorf("retried after %v, want the 2 s Retry-After", time.Since(start))
			}
			switch {
			case err == nil && tc.want != "":
				t.Errorf("latestPyPI succeeded, want %q", tc.want)
			case err != nil && (err.Error() != tc.want || errors.Is(err, ErrUpstream) != tc.upstream):
				t.Errorf("latestPyPI = %q (ErrUpstream %v), want %q (%v)", err, errors.Is(err, ErrUpstream), tc.want, tc.upstream)
			}
			if attempts != tc.attempts {
				t.Errorf("attempts = %d, want %d", attempts, tc.attempts)
			}
		})
	}
	t.Run("a body reset mid-read", func(t *testing.T) {
		attempts := 0
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			attempts++
			body := io.MultiReader(strings.NewReader(`{"info":{"vers`), errReader{syscall.ECONNRESET})
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body), Request: r}, nil
		})}
		_, err := newVersionResolver(client, forges{}, nil, slog.Default()).latestPyPI(t.Context(), "ruff", false)
		if err == nil || err.Error() != "pypi.org request failed. The connection ended before the answer was complete" || attempts != 1 {
			t.Errorf("latestPyPI = %v after %d attempts, want one attempt and the reset", err, attempts)
		}
	})
	t.Run("a spent budget", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		client := &http.Client{Transport: handlerTransport(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })}
		_, err := newVersionResolver(client, forges{}, nil, slog.Default()).latestPyPI(ctx, "ruff", false)
		if !errors.Is(err, ErrUpstream) || !strings.HasPrefix(err.Error(), "pypi.org request") {
			t.Errorf("latestPyPI = %v, want ErrUpstream naming pypi.org", err)
		}
	})
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
