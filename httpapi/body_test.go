package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cplieger/go/errcode"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/toolbelt/v3"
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
		"a padded null body is refused":                  {"/api/tools/update", strings.NewReader(" null\n"), http.StatusBadRequest, "bad_request"},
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

// TestRequestBodies_RefuseTextAndRepeats pins that a body the JSON grammar
// accepts but whose text is not Unicode, that names a member twice, or that
// carries a second value is refused as a body with its own message, before
// the engine sees it.
func TestRequestBodies_RefuseTextAndRepeats(t *testing.T) {
	const trailing = "the request body has data after its JSON value; send one JSON value and nothing after it"
	_, h := newHandler(t)
	for name, tc := range map[string]struct{ body, want string }{
		"a member named twice": {`{"names":["a"],"names":["b"]}`, bodyRepeatReason},
		"another letter case":  {`{"Names":["a"]}`, badBodyReason},
		"invalid UTF-8":        {"{\"names\":[\"a\xff\"]}", bodyTextReason},
		"a lone surrogate":     {`{"names":["a\ud800"]}`, bodyTextReason},
		"a second value":       {`{} {}`, trailing},
		"trailing bytes":       {`{}x`, trailing},
		"two nulls":            {`null null`, trailing},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/tools/update", strings.NewReader(tc.body)))
			var env struct {
				Message string `json:"message"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || rec.Code != http.StatusBadRequest || env.Message != tc.want {
				t.Errorf("POST /api/tools/update %s = %d %s, want 400 with %q", name, rec.Code, rec.Body.String(), tc.want)
			}
		})
	}
}

// An empty or null body names what to send instead of decoder text.
func TestRequestBodies_MissingNamesTheFix(t *testing.T) {
	_, h := newHandler(t)
	for _, body := range []string{"", " \r\n\t", "null", " null\n"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/tools/update", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"a JSON request body is required; the API reference lists its members"`) {
			t.Errorf("body %q answers %d %s, want it asked for", body, rec.Code, rec.Body.String())
		}
	}
}

// A noncharacter is Unicode text, so a body carrying one, raw or escaped, is
// accepted and stored as sent: the server takes back the text it serves.
func TestRequestBodies_AdmitNoncharacters(t *testing.T) {
	e, h := newHandler(t)
	for name, tc := range map[string]struct{ tool, desc, want string }{
		"escaped": {"nc-escaped", `a\uffff\ufdd0`, "a\uffff\ufdd0"},
		"raw":     {"nc-raw", "b\uffff", "b\uffff"},
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"name":"` + tc.tool + `","source":"manual","version":"1","disabled":true,"description":"` + tc.desc + `"}`
			if status, code := postCode(t, h, "/api/tools", strings.NewReader(body)); status != http.StatusAccepted {
				t.Fatalf("add = %d %q, want 202", status, code)
			}
			inv, err := e.Inventory()
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(inv.Tools, func(ti toolbelt.ToolInfo) bool { return ti.Name == tc.tool })
			if i < 0 || inv.Tools[i].Description != tc.want {
				t.Errorf("inventory row for %s = %d, want description %+q", tc.tool, i, tc.want)
			}
		})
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
	var write httpserver.ErrorResponder = func(w http.ResponseWriter, r *http.Request, status int, code errcode.Code, msg string) {
		calls++
		httpserver.WriteErrorBody(w, http.StatusTeapot, httpserver.NewErrorResponse(r, code, msg))
	}
	custom := WithErrors(write)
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

// A path or method no route serves is refused in the envelope, through the
// configured writer: RFC 9110 15.5.6 requires a 405 to carry Allow naming
// what the path does serve, and the mux's own plain-text body never shows.
func TestHandler_UnroutedRequestsAreEnvelopeRefusals(t *testing.T) {
	e, h := newHandler(t)
	cases := map[string]struct {
		method, path string
		status       int
		code, allow  string
	}{
		"method the prefix does not serve":  {http.MethodPut, "/api/tools", http.StatusMethodNotAllowed, "method_not_allowed", "GET, HEAD, POST"},
		"method a tool path does not serve": {http.MethodGet, "/api/tools/gh", http.StatusMethodNotAllowed, "method_not_allowed", "DELETE, PATCH"},
		"no route at all":                   {http.MethodGet, "/api/tools/jobs/a/b/c", http.StatusNotFound, "not_found", ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, http.NoBody))
			var env httpserver.ErrorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("%s %s: decode %q: %v", tc.method, tc.path, rec.Body.String(), err)
			}
			if rec.Code != tc.status || env.Code != errcode.Code(tc.code) {
				t.Errorf("%s %s = %d %q, want %d %q", tc.method, tc.path, rec.Code, env.Code, tc.status, tc.code)
			}
			if got := rec.Result().Header.Get("Allow"); got != tc.allow {
				t.Errorf("Allow = %q, want %q", got, tc.allow)
			}
		})
	}
	// net/http's ServeMux doc: a request for an unclean path is redirected to
	// the equivalent cleaner one, which then answers in its own right.
	t.Run("unclean path keeps the mux redirect", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/tools/x/../gh", http.NoBody))
		if loc := rec.Result().Header.Get("Location"); rec.Code != http.StatusTemporaryRedirect || loc != "/api/tools/gh" {
			t.Errorf("PUT /api/tools/x/../gh = %d Location %q, want 307 to /api/tools/gh", rec.Code, loc)
		}
	})
	// A host that presets Content-Length (http.Error deletes it) still gets the
	// whole envelope, as the mux's own reply did.
	t.Run("host preset Content-Length", func(t *testing.T) {
		preset := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "0")
			h.ServeHTTP(w, r)
		})
		srv := httptest.NewServer(preset)
		t.Cleanup(srv.Close)
		resp, err := srv.Client().Get(srv.URL + "/api/tools/jobs/a/b/c")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var env httpserver.ErrorResponse
		if err := json.NewDecoder(resp.Body).Decode(&env); err != nil || resp.StatusCode != http.StatusNotFound || env.Code != "not_found" {
			t.Errorf("GET unrouted = %d %q (%v), want 404 not_found in the body", resp.StatusCode, env.Code, err)
		}
	})
	// net/http's ServeMux answers a request for "*" with 400 before any match,
	// which needs no URL.
	t.Run("asterisk request keeps the mux 400", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, &http.Request{Method: http.MethodGet, RequestURI: "*", Header: http.Header{}, ProtoMajor: 1, ProtoMinor: 1})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET * = %d, want 400", rec.Code)
		}
	})
	t.Run("through WithErrors", func(t *testing.T) {
		var got []errcode.Code
		custom := WithErrors(func(w http.ResponseWriter, r *http.Request, status int, code errcode.Code, msg string) {
			got = append(got, code)
			httpserver.WriteErrorBody(w, http.StatusTeapot, httpserver.NewErrorResponse(r, code, msg))
		})
		hc := Handler(e, "/api/tools", custom)
		for _, req := range [][2]string{{http.MethodPut, "/api/tools"}, {http.MethodGet, "/api/tools/jobs/a/b/c"}} {
			rec := httptest.NewRecorder()
			hc.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), req[0], req[1], http.NoBody))
			if rec.Code != http.StatusTeapot {
				t.Errorf("%s %s = %d, want the custom writer's 418", req[0], req[1], rec.Code)
			}
		}
		if want := []errcode.Code{"method_not_allowed", "not_found"}; !slices.Equal(got, want) {
			t.Errorf("custom writer saw %q, want %q", got, want)
		}
	})
}

// Refusal bodies carry no host path and no echo of the sender's bytes: an
// unreadable state file is a server fault (500 with fixed text), and a body
// that fails to decode gets a fixed 400 whatever member it misnamed.
func TestRefusals_CarryNoPathOrEcho(t *testing.T) {
	t.Run("unreadable state file", func(t *testing.T) {
		dir := t.TempDir()
		e, err := toolbelt.New(&toolbelt.Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools")})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { shutdownForTest(t, e) })
		if _, err := e.Add(t.Context(), &toolbelt.AddRequest{Name: "x", Source: "manual", Version: "1", Disabled: true}); err != nil {
			t.Fatalf("seed: %v", err)
		}
		state := filepath.Join(dir, "tools-state.json")
		_ = os.Remove(state)
		if err := os.Mkdir(state, 0o700); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		Handler(e, "/api/tools").ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/tools/reconcile", strings.NewReader(`{"mode":"missing"}`)))
		var env httpserver.ErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode %q: %v", rec.Body.String(), err)
		}
		if rec.Code != http.StatusInternalServerError || env.Code != "internal_error" || env.Message != "internal error" {
			t.Errorf("reconcile = %d %q (%s), want 500 internal_error", rec.Code, env.Code, env.Message)
		}
		if strings.Contains(rec.Body.String(), dir) || strings.Contains(rec.Body.String(), "tools-state") {
			t.Errorf("body %q names the state file", rec.Body.String())
		}
	})
	t.Run("body that fails to decode", func(t *testing.T) {
		_, h := newHandler(t)
		// Distinct failures answer one fixed message, so no part of any body,
		// whole or partial, can be in it.
		for _, body := range []string{`{"secretish_member":1}`, `{"names":"secretish_value"}`, `{"names":[secretish_token`} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/tools/update", strings.NewReader(body)))
			var env httpserver.ErrorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode %q: %v", rec.Body.String(), err)
			}
			if rec.Code != http.StatusBadRequest || env.Code != "bad_request" || env.Message != badBodyReason {
				t.Errorf("update %s = %d %q %q, want 400 bad_request with the fixed reason", body, rec.Code, env.Code, env.Message)
			}
		}
	})
}

// An empty body's error, wrapped with detail of its own, answers the fixed
// text alone. Only httpserver builds a DecodeRefusalError, so the routes pin
// those.
func TestBodyRefusal_WritesTheFixedTextOnly(t *testing.T) {
	rec := httptest.NewRecorder()
	s := newRouteServer(nil, nil)
	s.bodyRefusal(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", http.NoBody), fmt.Errorf("%w: near secretish_input", io.EOF))
	var env httpserver.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if rec.Code != http.StatusBadRequest || env.Message != noBodyReason {
		t.Errorf("bodyRefusal(io.EOF) = %d %q, want 400 %q", rec.Code, env.Message, noBodyReason)
	}
}

// A refused body answers its class's fixed text and adds only the class, as
// reason, to the access line: no byte of the body and no offset. An empty
// body's line, which carries no class, gives the line's own attributes.
func TestBodyRefusal_TheAccessLineNamesTheClass(t *testing.T) {
	e, _ := newHandler(t)
	post := func(body string) (int, string, map[string]any) {
		t.Helper()
		var logs bytes.Buffer
		h := httpserver.Chain(Handler(e, "/api/tools"), httpserver.Logging(httpserver.WithLogger(slog.New(slog.NewJSONHandler(&logs, nil)))))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/tools/update", strings.NewReader(body)))
		var env httpserver.ErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("POST %q: body %q: %v", body, rec.Body.String(), err)
		}
		if strings.Contains(logs.String(), "secretish") {
			t.Errorf("POST %q: access line %q holds a byte of the body", body, logs.String())
		}
		var line map[string]any
		dec := json.NewDecoder(&logs)
		if err := dec.Decode(&line); err != nil || dec.More() {
			t.Fatalf("POST %q: want one access line, got %q (%v)", body, logs.String(), err)
		}
		return rec.Code, env.Message, line
	}
	_, _, own := post("")
	if _, ok := own["reason"]; ok {
		t.Fatalf("an empty body's access line %v carries a reason", own)
	}
	for body, want := range map[string]struct{ reason, message string }{
		`{"names":["secretish"]}x`:              {"trailing_data", bodyTrailingReason},
		`{"names":"secretish"}`:                 {"value_refused", badBodyReason},
		`{"secretish":1}`:                       {"unknown_member", badBodyReason},
		`{"names":[secretish`:                   {"malformed", badBodyReason},
		`{"names":["secretish"],"names":["b"]}`: {"repeated_member", bodyRepeatReason},
		`{"Names":["secretish"]}`:               {"unknown_member", badBodyReason},
		"{\"names\":[\"secretish\xff\"]}":       {"invalid_text", bodyTextReason},
		`{"names":` + strings.Repeat("[", 70):   {"over_limit", badBodyReason},
	} {
		status, message, line := post(body)
		if status != http.StatusBadRequest || message != want.message {
			t.Errorf("POST %q = %d %q, want 400 %q", body, status, message, want.message)
		}
		if line["reason"] != want.reason {
			t.Errorf("POST %q: access line reason = %v, want %q", body, line["reason"], want.reason)
		}
		for key := range line {
			if _, ok := own[key]; !ok && key != "reason" {
				t.Errorf("POST %q: access line adds %q = %v", body, key, line[key])
			}
		}
	}
}
