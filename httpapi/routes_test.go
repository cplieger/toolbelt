package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/cplieger/go/httpserver/v2"
	"github.com/cplieger/toolbelt/v3"
)

// The route table lists exactly the codes the package writes:
// TestCodeSpecs_matchSource holds that set to the source, so the table is
// compared against its keys rather than a second scan.
func TestRoutes_CodesAreTheCodesWritten(t *testing.T) {
	var written []string
	for _, c := range httpserverWritten {
		written = append(written, string(c))
	}
	for c := range CodeSpecs() {
		written = append(written, string(c))
	}
	slices.Sort(written)
	status := map[string]int{}
	for _, rt := range Routes() {
		for _, c := range rt.Codes {
			if s, ok := status[c.Code]; ok && s != c.Status {
				t.Errorf("code %s listed at %d and %d", c.Code, s, c.Status)
			}
			status[c.Code] = c.Status
			if c.Status < 400 || c.Status > 599 {
				t.Errorf("%s %s: code %s has status %d", rt.Method, rt.Suffix, c.Code, c.Status)
			}
		}
	}
	listed := make([]string, 0, len(status))
	for c := range status {
		listed = append(listed, c)
	}
	slices.Sort(listed)
	if !slices.Equal(listed, written) {
		t.Errorf("Routes lists codes %v, the package writes %v", listed, written)
	}
}

func TestRoutes_DescribeTheTable(t *testing.T) {
	rs := Routes()
	if len(rs) != len(routes) || len(rs) == 0 {
		t.Fatalf("Routes() has %d routes, the table %d", len(rs), len(routes))
	}
	for i, rt := range rs {
		id := rt.Method + " " + rt.Suffix
		if rt.Method != routes[i].method || rt.Suffix != routes[i].suffix {
			t.Errorf("route %d is %s, the table's %s %s", i, id, routes[i].method, routes[i].suffix)
		}
		if (rt.Response == nil) != (rt.Status == http.StatusNoContent) {
			t.Errorf("%s: response %v with status %d", id, rt.Response, rt.Status)
		}
		for _, typ := range []reflect.Type{rt.Request, rt.Query, rt.Params, rt.Response} {
			if typ != nil && (typ.Kind() != reflect.Struct || typ.Name() == "") {
				t.Errorf("%s: type %v is not a named struct", id, typ)
			}
		}
		var wild []string
		for seg := range strings.SplitSeq(rt.Suffix, "/") {
			if name, ok := strings.CutPrefix(seg, "{"); ok {
				wild = append(wild, strings.TrimSuffix(name, "}"))
			}
		}
		var tags []string
		if rt.Params != nil {
			for f := range rt.Params.Fields() {
				tags = append(tags, f.Tag.Get("json"))
			}
		}
		if !slices.Equal(tags, wild) {
			t.Errorf("%s: Params keys %v, wildcards %v", id, tags, wild)
		}
		want := http.StatusAccepted
		switch {
		case rt.Method == http.MethodGet || strings.HasSuffix(rt.Suffix, "/cancel"):
			want = http.StatusOK
		case rt.Method == http.MethodPut:
			want = http.StatusNoContent
		}
		if rt.Status != want {
			t.Errorf("%s: status %d, want %d", id, rt.Status, want)
		}
	}
}

// TestRoutes_HandlerServesItsRoute binds each route on a host mux as a host would, and checks the
// answers it gives match what the route declares.
func TestRoutes_HandlerServesItsRoute(t *testing.T) {
	e, _ := newHandler(t)
	mux := http.NewServeMux()
	byKey := map[string]Route{}
	for _, rt := range Routes() {
		mux.Handle(rt.Method+" /api/tools"+rt.Suffix, rt.Handler(e))
		byKey[rt.Method+" "+rt.Suffix] = rt
	}
	cases := []struct {
		method, suffix, path string
		want                 int
	}{
		{http.MethodGet, "", "/api/tools", http.StatusOK},
		{http.MethodGet, "/jobs", "/api/tools/jobs", http.StatusOK},
		{http.MethodPost, "/jobs/{id}/cancel", "/api/tools/jobs/nope/cancel", http.StatusNotFound},
		{http.MethodPost, "/catalog/refresh", "/api/tools/catalog/refresh", http.StatusConflict},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, http.NoBody))
		if rec.Code != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, rec.Code, tc.want)
		}
		if got := rec.Header().Get(cacheControlHeader); got != noStorePolicy {
			t.Errorf("%s %s: Cache-Control %q, want the package's policy", tc.method, tc.path, got)
		}
		if rec.Code < 400 {
			continue
		}
		var body struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		rt := byKey[tc.method+" "+tc.suffix]
		if !slices.Contains(rt.Codes, Code{Code: body.Code, Status: rec.Code}) {
			t.Errorf("%s %s answered %d %q, which its Codes %v lack", tc.method, tc.path, rec.Code, body.Code, rt.Codes)
		}
	}
}

// Every route has a unique <area>.<verb> name, and every write, and only a
// write, a resend class.
func TestRoutes_NamesAndResend(t *testing.T) {
	grammar := regexp.MustCompile(`^[a-z]+\.[a-z]+$`)
	seen := map[string]bool{}
	for _, rt := range Routes() {
		id := rt.Method + " " + rt.Suffix
		if !grammar.MatchString(rt.Name) || seen[rt.Name] {
			t.Errorf("%s: name %q is malformed or repeated", id, rt.Name)
		}
		seen[rt.Name] = true
		write := rt.Method != http.MethodGet
		if write != (rt.Resend == resendConverging || rt.Resend == resendDuplicating) || !write && rt.Resend != "" {
			t.Errorf("%s: resend %q", id, rt.Resend)
		}
	}
}

// A retryable refusal states its wait in Retry-After, the extended refusals
// name their detail type, and the route table carries both.
func TestRoutes_CodeFacts(t *testing.T) {
	want := map[string]Code{
		"tool_queue_full":                   {RetryAfter: queueRetry},
		"tool_shutting_down":                {RetryAfter: shutdownRetry},
		"tool_has_dependents":               {Detail: reflect.TypeFor[DependentsDetail]()},
		"tool_essential":                    {Detail: reflect.TypeFor[EssentialDetail]()},
		toolbelt.ErrorCodeGitHubRateLimited: {Detail: reflect.TypeFor[RateLimitDetail]()},
	}
	for _, rt := range Routes() {
		for _, c := range rt.Codes {
			if w := want[c.Code]; c.Detail != w.Detail || c.RetryAfter != w.RetryAfter {
				t.Errorf("%s %s: code %s facts %+v, want %+v", rt.Method, rt.Suffix, c.Code, c, w)
			}
		}
	}
	rec := httptest.NewRecorder()
	newRouteServer(nil, nil).writeEngineError(rec, httptest.NewRequest(http.MethodPost, "/", http.NoBody), toolbelt.ErrQueueFull)
	if got := rec.Header().Get("Retry-After"); got != "10" {
		t.Errorf("tool_queue_full Retry-After = %q, want 10", got)
	}
}

func TestReconcileRoute(t *testing.T) {
	e, h := newHandler(t)
	if code, _ := postCode(t, h, "/api/tools/reconcile", strings.NewReader(`{"mode":"missing"}`)); code != http.StatusAccepted {
		t.Errorf("reconcile of an empty manifest = %d, want 202", code)
	}
	if code, c := postCode(t, h, "/api/tools/reconcile", strings.NewReader(`{"mode":"all"}`)); code != http.StatusBadRequest || c != "bad_request" {
		t.Errorf("reconcile mode all = %d %q, want 400 bad_request", code, c)
	}
	if _, err := e.Add(t.Context(), &toolbelt.AddRequest{Name: "m", Source: toolbelt.SourceManual, Version: "1", Disabled: true}); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	for _, mode := range []string{"missing", "full"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/tools/reconcile", strings.NewReader(`{"mode":"`+mode+`"}`)))
		var jr JobResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &jr); err != nil || rec.Code != http.StatusAccepted || jr.Job == nil || jr.Job.Kind != toolbelt.JobKindReconcile {
			t.Errorf("reconcile %s = %d %s, want 202 with a reconcile job", mode, rec.Code, rec.Body.String())
		}
	}
}

// GET /manifest answers tools.json's bytes with their entity tag, and PUT
// writes over exactly the file that tag names.
func TestManifestRoutes(t *testing.T) {
	const doc = `{"entries":{"gh":{"name":"gh","source":"manual","version":"1","install":"true","essential":true}}}`
	e, h := newHandlerWithCatalog(t, doc)
	if _, err := e.Add(t.Context(), &toolbelt.AddRequest{Name: "gh", Disabled: true}); err != nil {
		t.Fatalf("Setup: add gh: %v", err)
	}
	put := func(body, ifMatch string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/tools/manifest", strings.NewReader(body))
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	codeOfBody := func(rec *httptest.ResponseRecorder) httpserver.ErrorCode {
		var env httpserver.ErrorResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		return env.Code
	}
	rec, _ := serve(t, h, http.MethodGet, "/api/tools/manifest", "")
	onDisk, err := e.ManifestBytes()
	if err != nil {
		t.Fatal(err)
	}
	etag := rec.Header().Get("ETag")
	if rec.Code != http.StatusOK || rec.Body.String() != string(onDisk) || etag != manifestETag(onDisk) {
		t.Fatalf("GET manifest = %d ETag %q %s, want 200 with the file and its tag", rec.Code, etag, rec.Body.String())
	}
	next := `{"version":2,"tools":{"gh":{"source":"manual","version":"2","disabled":true}}}`

	if rec := put(next, `"stale"`); rec.Code != http.StatusPreconditionFailed || codeOfBody(rec) != "precondition_failed" {
		t.Errorf("PUT with a stale tag = %d %s, want 412 precondition_failed", rec.Code, rec.Body.String())
	}
	if rec := put(`{"version":2,"tools":{"Bad Name":{}}}`, etag); rec.Code != http.StatusBadRequest || codeOfBody(rec) != "tool_manifest_invalid" {
		t.Errorf("PUT of an invalid manifest = %d %s, want 400 tool_manifest_invalid", rec.Code, rec.Body.String())
	}
	for name, body := range map[string]string{
		"misspelled tools": `{"version":2,"tool":{}}`,
		"misspelled field": `{"version":2,"tools":{"gh":{"source":"manual","version":"2","disbled":true}}}`,
	} {
		if rec := put(body, etag); rec.Code != http.StatusBadRequest || codeOfBody(rec) != "tool_manifest_invalid" {
			t.Errorf("PUT with a %s key = %d %s, want 400 tool_manifest_invalid", name, rec.Code, rec.Body.String())
		}
	}
	if rec := put(`{"version":2,"tools":{}}`, etag); rec.Code != http.StatusConflict || codeOfBody(rec) != "tool_essential" {
		t.Errorf("PUT dropping an essential tool = %d %s, want 409 tool_essential", rec.Code, rec.Body.String())
	}
	if got, _ := e.ManifestBytes(); string(got) != string(onDisk) {
		t.Errorf("a refused PUT changed tools.json to %s", got)
	}
	if rec := put(`{"version":2,"tools":{},"comment":["`+strings.Repeat("a", maxManifestBytes)+`"]}`, etag); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("PUT over 1 MiB = %d, want 413", rec.Code)
	}
	rec = put(next, etag)
	if rec.Code != http.StatusNoContent || rec.Header().Get("ETag") != manifestETag([]byte(next)) {
		t.Errorf("PUT with the current tag = %d ETag %q, want 204 with the new tag", rec.Code, rec.Header().Get("ETag"))
	}
	if got, _ := e.ManifestBytes(); string(got) != next {
		t.Errorf("tools.json after PUT = %s, want the body verbatim", got)
	}
	if rec := put(next, etag); rec.Code != http.StatusPreconditionFailed {
		t.Errorf("PUT with the replaced tag = %d, want 412", rec.Code)
	}
}
