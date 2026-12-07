package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cplieger/go/httpserver/v2"
)

// postCode sends body to path through h and returns the status and the code
// of the refusal, if any. A streamed body carries no Content-Length.
func postCode(t *testing.T, h http.Handler, path string, body io.Reader) (status int, code string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, body))
	var env struct {
		Code string `json:"code"`
	}
	if rec.Code >= 400 {
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("POST %s: decode %q: %v", path, rec.Body.String(), err)
		}
	}
	return rec.Code, env.Code
}

// A route with a request type takes exactly one JSON value naming only its
// fields, within 64 KiB of bytes read; a route without one ignores a body.
func TestRequestBodies(t *testing.T) {
	_, h := newHandler(t)
	big := `{"names":["` + strings.Repeat("a", maxBodyBytes) + `"]}`
	cases := map[string]struct {
		path     string
		body     io.Reader
		status   int
		wantCode string
	}{
		"a misspelt member is refused":                   {"/api/tools/update", strings.NewReader(`{"name":["x"]}`), http.StatusBadRequest, "bad_request"},
		"malformed JSON is refused":                      {"/api/tools/update", strings.NewReader(`{"names":`), http.StatusBadRequest, "bad_request"},
		"a second value is refused":                      {"/api/tools/update", strings.NewReader(`{} {}`), http.StatusBadRequest, "bad_request"},
		"trailing bytes are refused":                     {"/api/tools/update", strings.NewReader(`{}x`), http.StatusBadRequest, "bad_request"},
		"a missing body is refused":                      {"/api/tools/update", http.NoBody, http.StatusBadRequest, "bad_request"},
		"a null body is refused":                         {"/api/tools/update", strings.NewReader("null"), http.StatusBadRequest, "bad_request"},
		"an empty object updates all":                    {"/api/tools/update", strings.NewReader("{}\n"), http.StatusAccepted, ""},
		"an oversized body is 413":                       {"/api/tools/update", strings.NewReader(big), http.StatusRequestEntityTooLarge, "tool_body_too_large"},
		"an unsized oversized body is 413":               {"/api/tools/update", io.MultiReader(strings.NewReader(big)), http.StatusRequestEntityTooLarge, "tool_body_too_large"},
		"a malformed prefix of an oversized body is 413": {"/api/tools/update", io.MultiReader(strings.NewReader("{x"), strings.NewReader(strings.Repeat(" ", maxBodyBytes))), http.StatusRequestEntityTooLarge, "tool_body_too_large"},
		"a second value of an oversized body is 413":     {"/api/tools/update", io.MultiReader(strings.NewReader("{} {}"), strings.NewReader(strings.Repeat(" ", maxBodyBytes))), http.StatusRequestEntityTooLarge, "tool_body_too_large"},
		"an add with an unknown member":                  {"/api/tools", strings.NewReader(`{"name":"x","source":"manual","bogus":1}`), http.StatusBadRequest, "bad_request"},
		"a bodyless route ignores a body":                {"/api/tools/catalog/refresh", strings.NewReader(`{"anything":true}`), http.StatusConflict, "tool_not_configured"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			status, code := postCode(t, h, tc.path, tc.body)
			if status != tc.status || code != tc.wantCode {
				t.Errorf("POST %s = %d %q, want %d %q", tc.path, status, code, tc.status, tc.wantCode)
			}
		})
	}
}

// An empty or null body names what to send instead of decoder text.
func TestRequestBodies_MissingNamesTheFix(t *testing.T) {
	_, h := newHandler(t)
	for _, body := range []string{"", "null"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/tools/update", strings.NewReader(body)))
		if !strings.Contains(rec.Body.String(), errNoBody.Error()) {
			t.Errorf("body %q answers %d %s, want the %q message", body, rec.Code, rec.Body.String(), errNoBody)
		}
	}
}

// An add of a name the manifest holds is a state conflict, not a malformed
// request.
func TestAddRoute_ExistingNameIs409(t *testing.T) {
	_, h := newHandler(t)
	body := `{"name":"tmpl","source":"manual","version":"1","disabled":true}`
	if status, code := postCode(t, h, "/api/tools", strings.NewReader(body)); status != http.StatusAccepted {
		t.Fatalf("first add = %d %q, want 202", status, code)
	}
	if status, code := postCode(t, h, "/api/tools", strings.NewReader(body)); status != http.StatusConflict || code != "tool_exists" {
		t.Errorf("second add = %d %q, want 409 tool_exists", status, code)
	}
}

// Both constructors skip a nil Option and let the last WithErrors win, nil
// restoring the default writer.
func TestOptions(t *testing.T) {
	e, _ := newHandler(t)
	var calls int
	custom := WithErrors(func(w http.ResponseWriter, r *http.Request, status int, code httpserver.ErrorCode, msg string) {
		calls++
		httpserver.WriteErrorBody(w, http.StatusTeapot, httpserver.NewErrorResponse(r, code, msg))
	})
	builders := map[string]func(opts ...Option) http.Handler{
		"Handler": func(opts ...Option) http.Handler { return Handler(e, "/api/tools", opts...) },
		"Routes": func(opts ...Option) http.Handler {
			for _, rt := range Routes(opts...) {
				if rt.Method == http.MethodPost && rt.Suffix == "/catalog/refresh" {
					mux := http.NewServeMux()
					mux.Handle(rt.Method+" /api/tools"+rt.Suffix, rt.Handler(e))
					return mux
				}
			}
			t.Fatal("no refresh route")
			return nil
		},
	}
	for name, build := range builders {
		t.Run(name, func(t *testing.T) {
			calls = 0
			if status, _ := postCode(t, build(nil, custom), "/api/tools/catalog/refresh", http.NoBody); status != http.StatusTeapot || calls != 1 {
				t.Errorf("WithErrors after a nil option = %d with %d calls, want the custom writer", status, calls)
			}
			calls = 0
			status, code := postCode(t, build(custom, WithErrors(nil)), "/api/tools/catalog/refresh", http.NoBody)
			if status != http.StatusConflict || code != "tool_not_configured" || calls != 0 {
				t.Errorf("WithErrors(nil) last = %d %q with %d custom calls, want the default 409", status, code, calls)
			}
		})
	}
}
