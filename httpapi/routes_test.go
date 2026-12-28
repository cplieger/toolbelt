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

	"github.com/cplieger/toolbelt/v3"
)

// The route table lists exactly the codes the package writes:
// TestCodeSpecs_matchSource holds that set to the source, so the table is
// compared against its keys rather than a second scan. method_not_allowed is
// Handler's 405 for a method the path does not serve, which no route lists: a
// host that binds Routes answers it itself.
func TestRoutes_CodesAreTheCodesWritten(t *testing.T) {
	var written []string
	for _, c := range httpserverWritten {
		if c != "method_not_allowed" {
			written = append(written, string(c))
		}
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
		if rt.Response == nil {
			t.Errorf("%s: no response type", id)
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
		if rt.Method == http.MethodGet || rt.Method == http.MethodPut || strings.HasSuffix(rt.Suffix, "/cancel") {
			want = http.StatusOK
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
		"tool_queue_full":                  {RetryAfter: queueRetry},
		"tool_shutting_down":               {RetryAfter: shutdownRetry},
		"tool_has_dependents":              {Detail: reflect.TypeFor[DependentsDetail]()},
		"tool_essential":                   {Detail: reflect.TypeFor[EssentialDetail]()},
		toolbelt.ErrorCodeForgeRateLimited: {Detail: reflect.TypeFor[RateLimitDetail]()},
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

// An install sent again queues another job, which is what its resend class
// says.
func TestRoutes_InstallResendDuplicates(t *testing.T) {
	e, h := newHandler(t)
	if _, err := e.Add(t.Context(), &toolbelt.AddRequest{Name: "m", Source: toolbelt.SourceManual, Version: "1", Install: "true"}); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	var ids []string
	for range 2 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/tools/m/install", http.NoBody))
		var jr JobResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &jr); err != nil || rec.Code != http.StatusAccepted || jr.Job == nil {
			t.Fatalf("install = %d %s, want 202 with a job", rec.Code, rec.Body.String())
		}
		ids = append(ids, jr.Job.ID)
	}
	for _, rt := range Routes() {
		if rt.Name == "tools.install" && (ids[0] == ids[1]) != (rt.Resend == resendConverging) {
			t.Errorf("install resend %q, but two sends queued jobs %v", rt.Resend, ids)
		}
	}
}
