package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/go/core/errcode"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/toolbelt/v3"
)

// newServer builds an engine on temp dirs and serves the projection at
// /api/tools.
func newServer(t *testing.T) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	e, err := toolbelt.New(&toolbelt.Config{
		ConfigDir: dir,
		ToolsDir:  dir + "/tools",
		Logger:    slog.Default(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	h := Handler(e, "/api/tools")
	mux := http.NewServeMux()
	mux.Handle("/api/tools", h)
	mux.Handle("/api/tools/", h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// shutdownForTest shuts e down under a bound of its own: t's context is
// already cancelled when a cleanup runs.
func shutdownForTest(t *testing.T, e *toolbelt.Engine) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.Shutdown(ctx); err != nil {
		t.Errorf("Shutdown: %v", err)
	}
}

// call issues a JSON request and decodes the response body into out
// (when non-nil), returning the status code.
func call(t *testing.T, srv *httptest.Server, method, path, body string, out any) int {
	t.Helper()
	var rdr *strings.Reader
	if body == "" {
		rdr = strings.NewReader("")
	} else {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if out != nil {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			t.Fatalf("%s %s: decode: %v", method, path, err)
		}
	}
	return res.StatusCode
}

// waitDone polls the jobs endpoint until the named job finishes.
func waitDone(t *testing.T, srv *httptest.Server, jobID string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var jr JobsResponse
		call(t, srv, http.MethodGet, "/api/tools/jobs", "", &jr)
		for _, r := range jr.Recent {
			if r.ID == jobID {
				if r.State != toolbelt.JobDone {
					t.Fatalf("job %s = %+v", jobID, r)
				}
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("job %s never finished", jobID)
}

// addBody is an add request whose install command writes a RUNNABLE stub
// into $BIN. The engine's install probe executes what it finds there, so
// a fixture that only creates a file reads as not installed.
func addBody(name string) string {
	install := fmt.Sprintf(`printf "#!/bin/sh\necho %s $VERSION\n" > "$BIN/%s" && chmod 755 "$BIN/%s"`,
		name, name, name)
	cmd, err := json.Marshal(install)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf(`{"name":%q,"source":"manual","version":"1","install":%s}`, name, cmd)
}

func TestRoutes_EndToEnd(t *testing.T) {
	srv := newServer(t)

	// Empty inventory.
	var inv toolbelt.Inventory
	if code := call(t, srv, http.MethodGet, "/api/tools", "", &inv); code != http.StatusOK {
		t.Fatalf("GET inventory = %d", code)
	}
	if len(inv.Tools) != 0 {
		t.Fatalf("fresh inventory = %+v", inv.Tools)
	}

	// Add a manual tool: 202 + job.
	var jr JobResponse
	if code := call(t, srv, http.MethodPost, "/api/tools", addBody("t1"), &jr); code != http.StatusAccepted {
		t.Fatalf("POST add = %d", code)
	}
	if jr.Job == nil {
		t.Fatal("add returned no job")
	}
	waitDone(t, srv, jr.Job.ID)

	// Row shows installed.
	call(t, srv, http.MethodGet, "/api/tools", "", &inv)
	if len(inv.Tools) != 1 || !inv.Tools[0].Installed {
		t.Fatalf("inventory after install = %+v", inv.Tools)
	}

	// Disable via PATCH: 202 + disable job; row flips.
	if code := call(t, srv, http.MethodPatch, "/api/tools/t1", `{"disabled":true}`, &jr); code != http.StatusAccepted {
		t.Fatalf("PATCH disable = %d", code)
	}
	waitDone(t, srv, jr.Job.ID)
	call(t, srv, http.MethodGet, "/api/tools", "", &inv)
	if inv.Tools[0].Installed || !inv.Tools[0].Disabled {
		t.Fatalf("row after disable = %+v", inv.Tools[0])
	}

	// Install on a disabled template: 409 code=disabled.
	var errBody struct {
		Code string `json:"code"`
	}
	if code := call(t, srv, http.MethodPost, "/api/tools/t1/install", "", &errBody); code != http.StatusConflict || errBody.Code != "tool_disabled" {
		t.Fatalf("install disabled = %d code=%q", code, errBody.Code)
	}

	// Enable via PATCH installs again.
	if code := call(t, srv, http.MethodPatch, "/api/tools/t1", `{"disabled":false}`, &jr); code != http.StatusAccepted {
		t.Fatalf("PATCH enable = %d", code)
	}
	waitDone(t, srv, jr.Job.ID)

	// Unknown tool: 404.
	if code := call(t, srv, http.MethodPatch, "/api/tools/nope", `{"pin":true}`, &errBody); code != http.StatusNotFound {
		t.Fatalf("PATCH unknown = %d", code)
	}

	// Cancel unknown job: 404.
	if code := call(t, srv, http.MethodPost, "/api/tools/jobs/tj-nope/cancel", "", &errBody); code != http.StatusNotFound {
		t.Fatalf("cancel unknown = %d", code)
	}
}

// slowAddBody is addBody with the install stalled, so the job stays
// running long enough for the cancel route to catch it.
func slowAddBody(name string) string {
	install := fmt.Sprintf(`sleep 3 && printf "#!/bin/sh\necho %s $VERSION\n" > "$BIN/%s" && chmod 755 "$BIN/%s"`,
		name, name, name)
	cmd, err := json.Marshal(install)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf(`{"name":%q,"source":"manual","version":"1","install":%s}`, name, cmd)
}

// rawJobs is the jobs route decoded without the library's types: the
// point is what an operator (or an older consumer) literally receives.
func rawJobs(t *testing.T, srv *httptest.Server) []map[string]any {
	t.Helper()
	var body struct {
		Active map[string]any   `json:"active"`
		Recent []map[string]any `json:"recent"`
	}
	call(t, srv, http.MethodGet, "/api/tools/jobs", "", &body)
	if body.Active != nil {
		return append([]map[string]any{body.Active}, body.Recent...)
	}
	return body.Recent
}

// waitRawJob polls the jobs route until the id shows up in a terminal
// state and returns its raw payload.
func waitRawJob(t *testing.T, srv *httptest.Server, jobID string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		for _, j := range rawJobs(t, srv) {
			if j["id"] != jobID {
				continue
			}
			switch j["state"] {
			case toolbelt.JobDone, toolbelt.JobFailed, toolbelt.JobCancelled:
				return j
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("job %s never finished", jobID)
	return nil
}

// TestCancelRoute_ReportsCallerCause: a cancellation through the route is
// an operator action, and the JSON must say so. The addition is additive
// — a job nobody cancelled carries no cancel_cause key at all, so an
// older consumer's payload is unchanged.
func TestCancelRoute_ReportsCallerCause(t *testing.T) {
	srv := newServer(t)

	var done JobResponse
	call(t, srv, http.MethodPost, "/api/tools", addBody("finished"), &done)
	waitDone(t, srv, done.Job.ID)

	var slow JobResponse
	if code := call(t, srv, http.MethodPost, "/api/tools", slowAddBody("stalled"), &slow); code != http.StatusAccepted {
		t.Fatalf("POST add slow = %d", code)
	}
	if code := call(t, srv, http.MethodPost, "/api/tools/jobs/"+slow.Job.ID+"/cancel", "", nil); code != http.StatusOK {
		t.Fatalf("POST cancel = %d", code)
	}

	cases := map[string]struct {
		jobID string
		// wantState is the state field the payload must still carry;
		// wantCause is the cancel_cause value ("" = key must be absent).
		wantState string
		wantCause string
	}{
		"cancelled job names the caller": {
			jobID: slow.Job.ID, wantState: toolbelt.JobCancelled, wantCause: string(toolbelt.CancelCaller),
		},
		"finished job carries no cause key": {
			jobID: done.Job.ID, wantState: toolbelt.JobDone, wantCause: "",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			raw := waitRawJob(t, srv, tc.jobID)
			if raw["state"] != tc.wantState {
				t.Fatalf("state = %v, want %s (payload %v)", raw["state"], tc.wantState, raw)
			}
			got, present := raw["cancel_cause"]
			if tc.wantCause == "" {
				if present {
					t.Errorf("cancel_cause = %v, want the key absent", got)
				}
				return
			}
			if got != tc.wantCause {
				t.Errorf("cancel_cause = %v (present=%v), want %q", got, present, tc.wantCause)
			}
		})
	}
}

func TestRoutes_DependentsConflict(t *testing.T) {
	srv := newServer(t)
	var jr JobResponse
	call(t, srv, http.MethodPost, "/api/tools", addBody("base"), &jr)
	waitDone(t, srv, jr.Job.ID)
	for _, name := range []string{"dep", "dep2"} {
		head := `{"name":"` + name + `","source":"manual","version":"1",`
		call(t, srv, http.MethodPost, "/api/tools", head+`"requires":["base"],`+strings.TrimPrefix(addBody(name), head), &jr)
		waitDone(t, srv, jr.Job.ID)
	}

	// DELETE without force: 409 has_dependents naming both.
	var conflict struct {
		Code       string   `json:"code"`
		Dependents []string `json:"dependents"`
	}
	if code := call(t, srv, http.MethodDelete, "/api/tools/base", "", &conflict); code != http.StatusConflict {
		t.Fatalf("DELETE with dependents = %d", code)
	}
	if conflict.Code != "tool_has_dependents" || !slices.Equal(conflict.Dependents, []string{"dep", "dep2"}) {
		t.Fatalf("conflict body = %+v", conflict)
	}

	// A yes that leaves one out is no yes to it.
	for _, force := range []string{"1", "other", "dep"} {
		if code := call(t, srv, http.MethodDelete, "/api/tools/base?force="+force, "", &conflict); code != http.StatusConflict {
			t.Fatalf("DELETE with force=%s = %d, want 409", force, code)
		}
	}
	var rm RemoveResponse
	if code := call(t, srv, http.MethodDelete, "/api/tools/base?force=x,dep&force=dep2", "", &rm); code != http.StatusAccepted {
		t.Fatalf("DELETE that names both = %d", code)
	}
	if rm.Job == nil || len(rm.Dependents) != 2 {
		t.Fatalf("remove response = %+v", rm)
	}
}

// Whoever polls takes the output of one job and not of all.
func TestRoutes_JobsWithTheOutputOfOne(t *testing.T) {
	srv := newServer(t)
	ids := map[string]string{}
	for _, name := range []string{"one", "two"} {
		var jr JobResponse
		call(t, srv, http.MethodPost, "/api/tools", addBody(name), &jr)
		waitDone(t, srv, jr.Job.ID)
		ids[name] = jr.Job.ID
	}
	for query, want := range map[string][]string{"": {"one", "two"}, "?output=" + ids["one"]: {"one"}, "?output=": nil} {
		var jobs JobsResponse
		if code := call(t, srv, http.MethodGet, "/api/tools/jobs"+query, "", &jobs); code != http.StatusOK || jobs.Waiting == nil {
			t.Fatalf("GET jobs%s = %d, waiting %v; want 200 and a list", query, code, jobs.Waiting)
		}
		var with []string
		for _, j := range jobs.Recent {
			if len(j.OutputTail) > 0 {
				with = append(with, j.Names...)
			}
		}
		slices.Sort(with)
		if !slices.Equal(with, want) {
			t.Errorf("GET jobs%s has the output of %q, want %q", query, with, want)
		}
	}

	var running JobResponse
	call(t, srv, http.MethodPost, "/api/tools", `{"name":"slow","source":"manual","version":"1","install":"echo begun; exec sleep 30"}`, &running)
	hasOutput := func(query string) bool {
		var jobs JobsResponse
		call(t, srv, http.MethodGet, "/api/tools/jobs"+query, "", &jobs)
		return jobs.Active != nil && jobs.Active.ID == running.Job.ID && len(jobs.Active.OutputTail) > 0
	}
	for deadline := time.Now().Add(5 * time.Second); !hasOutput("?output=" + running.Job.ID); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("GET jobs?output=<the running job> never had its output")
		}
	}
	if hasOutput("?output=") {
		t.Error("GET jobs?output= has the running job's output, want none")
	}
}

func TestRoutes_SearchAndBadBody(t *testing.T) {
	srv := newServer(t)
	var sr SearchResponse
	if code := call(t, srv, http.MethodGet, "/api/tools/search?q=anything", "", &sr); code != http.StatusOK {
		t.Fatalf("GET search = %d", code)
	}
	if sr.Results == nil {
		t.Fatal("search results should be an empty array, not null")
	}
	var errBody struct {
		Code string `json:"code"`
	}
	if code := call(t, srv, http.MethodPost, "/api/tools", `{"name": bogus`, &errBody); code != http.StatusBadRequest {
		t.Fatalf("bad body = %d", code)
	}
}

// newRefreshServer is newServer with catalog refresh configured (an
// unreachable URL: route-level tests need the enqueue, not the fetch).
func newRefreshServer(t *testing.T) *httptest.Server {
	t.Helper()
	return newRefreshServerAt(t, "https://catalog.invalid/tool-catalog.json")
}

// newRefreshServerAt is newRefreshServer with the refresh URL given.
func newRefreshServerAt(t *testing.T, refreshURL string) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	e, err := toolbelt.New(&toolbelt.Config{
		ConfigDir: dir,
		ToolsDir:  dir + "/tools",
		Logger:    slog.Default(),
		Refresh:   &toolbelt.CatalogRefresh{URL: refreshURL},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	h := Handler(e, "/api/tools")
	mux := http.NewServeMux()
	mux.Handle("/api/tools", h)
	mux.Handle("/api/tools/", h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestCatalogInfoRoute(t *testing.T) {
	srv := newServer(t)
	var info toolbelt.CatalogInfo
	if code := call(t, srv, http.MethodGet, "/api/tools/catalog", "", &info); code != http.StatusOK {
		t.Fatalf("GET catalog = %d", code)
	}
	if info.Source != toolbelt.CatalogSourceNone || info.Scheduled || info.Entries != 0 {
		t.Errorf("info = %+v", info)
	}
}

// TestCatalogInfoRoute_ServesOnlyTheURLOrigin keeps the refresh URL's
// userinfo, path and query, any of which can hold a credential, out of the
// served catalog info.
func TestCatalogInfoRoute_ServesOnlyTheURLOrigin(t *testing.T) {
	const marker = "MARKER-sig"
	srv := newRefreshServerAt(t, "https://user:"+marker+"@catalog.invalid/p/"+marker+"/c.json?sig="+marker+"#"+marker)
	res, err := srv.Client().Get(srv.URL + "/api/tools/catalog")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	var info toolbelt.CatalogInfo
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if info.URL != "https://catalog.invalid" || strings.Contains(string(body), marker) {
		t.Errorf("GET catalog = %s, want url https://catalog.invalid and no other part of the URL", body)
	}
}

func TestCatalogRefreshRoute(t *testing.T) {
	t.Run("unconfigured refuses with tool_not_configured", func(t *testing.T) {
		srv := newServer(t)
		var errBody struct {
			Code string `json:"code"`
		}
		code := call(t, srv, http.MethodPost, "/api/tools/catalog/refresh", "", &errBody)
		if code != http.StatusConflict || errBody.Code != "tool_not_configured" {
			t.Errorf("POST refresh = %d code=%q, want 409 tool_not_configured", code, errBody.Code)
		}
	})

	t.Run("configured returns 202 with the job", func(t *testing.T) {
		srv := newRefreshServer(t)
		var jr JobResponse
		code := call(t, srv, http.MethodPost, "/api/tools/catalog/refresh", "", &jr)
		if code != http.StatusAccepted || jr.Job == nil {
			t.Fatalf("POST refresh = %d job=%v, want 202 with job", code, jr.Job)
		}
		if jr.Job.Kind != toolbelt.JobKindCatalogRefresh {
			t.Errorf("job kind = %q", jr.Job.Kind)
		}
	})
}

// TestQueueRefusals: a job the queue cannot take is a transient server
// condition (RFC 9110 15.6.4), so it is a coded 503 rather than a 400 that
// tells the client its request was malformed.
func TestQueueRefusals(t *testing.T) {
	post := func(t *testing.T, h http.Handler) (int, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/tools/update", strings.NewReader("{}")))
		var body struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode %q: %v", rec.Body.String(), err)
		}
		return rec.Code, body.Code
	}
	t.Run("a full queue is 503 queue_full", func(t *testing.T) {
		e, h := newHandler(t)
		slow, err := e.Add(t.Context(), &toolbelt.AddRequest{
			Name: "slow", Source: toolbelt.SourceManual, Version: "1", Install: "exec sleep 30",
		})
		if err != nil {
			t.Fatalf("Setup: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for active, _, _ := e.Jobs(); active == nil || active.ID != slow.ID || active.State != toolbelt.JobRunning; active, _, _ = e.Jobs() {
			if time.Now().After(deadline) {
				t.Fatal("Setup: slow job never started")
			}
			time.Sleep(10 * time.Millisecond)
		}
		for range 100 {
			if _, err = e.Update(); err != nil {
				break
			}
		}
		if !errors.Is(err, toolbelt.ErrQueueFull) {
			t.Fatalf("Setup: Update on a full queue = %v, want ErrQueueFull", err)
		}

		if code, errCode := post(t, h); code != http.StatusServiceUnavailable || errCode != "tool_queue_full" {
			t.Errorf("POST update on a full queue = %d %q, want 503 tool_queue_full", code, errCode)
		}
	})
	t.Run("a closed engine is 503 shutting_down", func(t *testing.T) {
		e, h := newHandler(t)
		shutdownForTest(t, e)
		if _, err := e.Update(); !errors.Is(err, toolbelt.ErrShuttingDown) {
			t.Errorf("Update after Shutdown = %v, want ErrShuttingDown", err)
		}

		if code, errCode := post(t, h); code != http.StatusServiceUnavailable || errCode != "tool_shutting_down" {
			t.Errorf("POST update after Shutdown = %d %q, want 503 tool_shutting_down", code, errCode)
		}
		if _, err := e.Inventory(); !errors.Is(err, toolbelt.ErrShuttingDown) {
			t.Errorf("Inventory after Shutdown = %v, want ErrShuttingDown", err)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/tools", http.NoBody))
		var body struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusServiceUnavailable || body.Code != "tool_shutting_down" {
			t.Errorf("GET inventory after Shutdown = %d %q (%v), want 503 tool_shutting_down", rec.Code, body.Code, err)
		}
		if _, err := e.SearchWithCounts("x"); !errors.Is(err, toolbelt.ErrShuttingDown) {
			t.Errorf("SearchWithCounts after Shutdown = %v, want ErrShuttingDown", err)
		}
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/tools/search?q=x", http.NoBody))
		var refused struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &refused); err != nil || rec.Code != http.StatusServiceUnavailable || refused.Code != "tool_shutting_down" {
			t.Errorf("GET search after Shutdown = %d %q (%v), want 503 tool_shutting_down", rec.Code, refused.Code, err)
		}
		if got := rec.Header().Get("Retry-After"); got != "30" {
			t.Errorf("GET search after Shutdown Retry-After = %q, want 30", got)
		}
		routes := Routes()
		i := slices.IndexFunc(routes, func(rt Route) bool { return rt.Name == "tools.search" })
		if i < 0 {
			t.Fatal("Routes() has no tools.search route")
		}
		if codes := routes[i].Codes; !slices.Contains(codes, Code{Code: "tool_shutting_down", Status: http.StatusServiceUnavailable, RetryAfter: 30 * time.Second}) {
			t.Errorf("Routes() tools.search codes = %+v, want tool_shutting_down, 503, a 30s retry", codes)
		}
	})
}

// --- cache policy ---------------------------------------------------
//
// The projection owns Cache-Control: no-store on every response it
// produces. The tests below enumerate the route table rather than a
// hand-picked list, so a route added to `routes` is covered without
// them being touched.

// newHandler builds an engine on temp dirs and returns the projection
// mounted at /api/tools, served in-process: these tests assert on
// response headers, which needs no listener.
func newHandler(t *testing.T) (*toolbelt.Engine, http.Handler) {
	t.Helper()
	return newHandlerWithCatalog(t, "")
}

// newHandlerWithCatalog is newHandler over a compiled catalog. An empty
// doc leaves CatalogPath unset, which is the degraded mode newHandler
// wants; a doc is what a refusal derived from catalog data needs.
func newHandlerWithCatalog(t *testing.T, doc string) (*toolbelt.Engine, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	cfg := &toolbelt.Config{
		ConfigDir: dir,
		ToolsDir:  dir + "/tools",
		Logger:    slog.Default(),
	}
	if doc != "" {
		cfg.CatalogPath = filepath.Join(dir, "tool-catalog.json")
		if err := os.WriteFile(cfg.CatalogPath, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e, err := toolbelt.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	return e, Handler(e, "/api/tools")
}

// statusSnapshotRecorder records the response header map at the instant
// the response is committed. A Cache-Control set after WriteHeader is
// silently dropped on the wire, so "present in the map when the status
// is written" — not "present on the recorder afterwards" — is the
// property that matters, and only a writer that observes the commit can
// tell the two apart. Write is intercepted too, so a handler that
// commits implicitly by writing a body is snapshotted as well.
type statusSnapshotRecorder struct {
	*httptest.ResponseRecorder
	atCommit http.Header
}

func (w *statusSnapshotRecorder) snap() {
	if w.atCommit == nil {
		w.atCommit = w.Header().Clone()
	}
}

func (w *statusSnapshotRecorder) WriteHeader(code int) {
	w.snap()
	w.ResponseRecorder.WriteHeader(code)
}

func (w *statusSnapshotRecorder) Write(b []byte) (int, error) {
	w.snap()
	return w.ResponseRecorder.Write(b)
}

// serve issues method+path against h and returns the recorder together
// with the header map as it stood when the response was committed.
func serve(t *testing.T, h http.Handler, method, path, body string) (*httptest.ResponseRecorder, http.Header) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := &statusSnapshotRecorder{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(rec, req)
	if rec.atCommit == nil {
		t.Fatalf("%s %s: handler committed no response at all", method, path)
	}
	return rec.ResponseRecorder, rec.atCommit
}

// assertCachePolicy checks the response carried exactly one
// Cache-Control value, equal to want, both at the moment of commit and
// on the committed response the client receives.
func assertCachePolicy(t *testing.T, rec *httptest.ResponseRecorder, atCommit http.Header, want string) {
	t.Helper()
	if got := atCommit.Values(cacheControlHeader); len(got) != 1 || got[0] != want {
		t.Errorf("Cache-Control when the status was written = %v, want exactly [%q]", got, want)
	}
	if got := rec.Result().Header.Values(cacheControlHeader); len(got) != 1 || got[0] != want {
		t.Errorf("Cache-Control on the committed response = %v, want exactly [%q]", got, want)
	}
}

// wildcardValues fills the route table's ServeMux wildcards for the
// enumeration test. Values that resolve to nothing are deliberate: an
// unrouted name is an error path, and error paths carry the policy too.
var wildcardValues = map[string]string{
	"{name}": "no-such-tool",
	"{id}":   "tj-no-such-job",
}

// routePath turns a route table suffix into a concrete request path
// under prefix. A wildcard with no test value fails loudly instead of
// requesting a literal "{x}" path, so a route added with a new wildcard
// name is caught here rather than passing vacuously.
func routePath(t *testing.T, prefix, suffix string) string {
	t.Helper()
	for seg := range strings.SplitSeq(suffix, "/") {
		if !strings.HasPrefix(seg, "{") {
			continue
		}
		v, ok := wildcardValues[seg]
		if !ok {
			t.Fatalf("route suffix %q uses wildcard %s with no test value: add one to wildcardValues", suffix, seg)
		}
		suffix = strings.Replace(suffix, seg, v, 1)
	}
	return prefix + suffix
}

// TestCachePolicy_EveryRouteInTheTable walks the same slice Handler
// registers from, so a route added to the projection is asserted here
// automatically: it must commit a response, and that response must
// carry the no-store policy before its status goes out.
func TestCachePolicy_EveryRouteInTheTable(t *testing.T) {
	_, h := newHandler(t)
	if len(routes) == 0 {
		t.Fatal("route table is empty: the enumeration below would assert nothing")
	}
	for _, rt := range routes {
		suffix := rt.suffix
		if suffix == "" {
			suffix = " (the mount prefix)"
		}
		t.Run(rt.method+suffix, func(t *testing.T) {
			rec, atCommit := serve(t, h, rt.method, routePath(t, "/api/tools", rt.suffix), "")
			assertCachePolicy(t, rec, atCommit, noStorePolicy)
		})
	}
}

// seedTool records an enabled manual entry whose install writes a
// RUNNABLE stub, the same fixture shape addBody uses over HTTP.
func seedTool(t *testing.T, e *toolbelt.Engine, name string, requires ...string) {
	t.Helper()
	install := fmt.Sprintf(`printf "#!/bin/sh\necho %s $VERSION\n" > "$BIN/%s" && chmod 755 "$BIN/%s"`,
		name, name, name)
	if _, err := e.Add(t.Context(), &toolbelt.AddRequest{
		Name: name, Source: "manual", Version: "1", Install: install, Requires: requires,
	}); err != nil {
		t.Fatalf("seed %s: %v", name, err)
	}
}

// TestCachePolicy_EveryWriterClass covers each distinct response writer
// the package reaches — success bodies, the 202 job envelope, the
// decode rejection, every writeEngineError branch, and the responses
// the mux generates for a method or path it does not serve. Fixtures
// are disabled templates: the dependents and disabled refusals read the
// manifest, so no install has to run.
func TestCachePolicy_EveryWriterClass(t *testing.T) {
	e, h := newHandler(t)
	// A disabled template for the install refusal, plus an enabled pair
	// for the dependents refusal — only ENABLED dependents block a
	// remove, so the blocker cannot be a template.
	if _, err := e.Add(t.Context(), &toolbelt.AddRequest{
		Name: "tmpl", Source: "manual", Version: "1", Disabled: true,
	}); err != nil {
		t.Fatalf("seed template: %v", err)
	}
	seedTool(t, e, "base")
	seedTool(t, e, "dep", "base")

	cases := map[string]struct {
		method, path, body string
		wantStatus         int
	}{
		"200 inventory":            {http.MethodGet, "/api/tools", "", http.StatusOK},
		"200 search":               {http.MethodGet, "/api/tools/search?q=x", "", http.StatusOK},
		"200 jobs":                 {http.MethodGet, "/api/tools/jobs", "", http.StatusOK},
		"200 catalog":              {http.MethodGet, "/api/tools/catalog", "", http.StatusOK},
		"202 template add":         {http.MethodPost, "/api/tools", `{"name":"tmpl2","source":"manual","version":"1","disabled":true}`, http.StatusAccepted},
		"202 patch":                {http.MethodPatch, "/api/tools/base", `{"pin":true}`, http.StatusAccepted},
		"202 update":               {http.MethodPost, "/api/tools/update", "{}", http.StatusAccepted},
		"400 decode failure":       {http.MethodPost, "/api/tools", `{"name": bogus`, http.StatusBadRequest},
		"404 unknown tool":         {http.MethodPatch, "/api/tools/nope", `{"pin":true}`, http.StatusNotFound},
		"404 unknown job":          {http.MethodPost, "/api/tools/jobs/tj-nope/cancel", "", http.StatusNotFound},
		"409 install a template":   {http.MethodPost, "/api/tools/tmpl/install", "", http.StatusConflict},
		"409 has dependents":       {http.MethodDelete, "/api/tools/base", "", http.StatusConflict},
		"409 refresh unconfigured": {http.MethodPost, "/api/tools/catalog/refresh", "", http.StatusConflict},

		"mux: method the path does not serve": {http.MethodPut, "/api/tools", "", http.StatusMethodNotAllowed},
		"mux: no route at all":                {http.MethodGet, "/api/tools/jobs/a/b/c", "", http.StatusNotFound},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec, atCommit := serve(t, h, tc.method, tc.path, tc.body)
			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d (body %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			assertCachePolicy(t, rec, atCommit, noStorePolicy)
		})
	}
}

// TestRoutes_EssentialRemovalIsACodedRefusal covers the writeEngineError
// arm the table above cannot reach: the refusal is derived from catalog
// data, so it needs a catalog declaring a tool essential.
//
// The code is the whole point — the default arm answers 400 bad_request,
// which a client cannot tell from a malformed request. Both spellings of
// the DELETE go through it: the cascade is how an essential tool would
// otherwise leave as somebody else's collateral.
func TestRoutes_EssentialRemovalIsACodedRefusal(t *testing.T) {
	const doc = `{"entries":{"gh":{"name":"gh","source":"manual","version":"1","install":"true","essential":true}}}`
	e, h := newHandlerWithCatalog(t, doc)
	if _, err := e.Add(t.Context(), &toolbelt.AddRequest{Name: "gh", Disabled: true}); err != nil {
		t.Fatalf("Setup: add gh: %v", err)
	}
	for _, path := range []string{"/api/tools/gh", "/api/tools/gh?force=1"} {
		t.Run(path, func(t *testing.T) {
			rec, atCommit := serve(t, h, http.MethodDelete, path, "")
			if rec.Code != http.StatusConflict {
				t.Fatalf("DELETE %s = %d, want 409 (body %s)", path, rec.Code, rec.Body.String())
			}
			var env struct {
				Message string `json:"message"`
				Code    string `json:"code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("DELETE %s: decode %s: %v", path, rec.Body.String(), err)
			}
			if env.Code != "tool_essential" {
				t.Errorf("DELETE %s code = %q, want %q", path, env.Code, "tool_essential")
			}
			if !strings.Contains(env.Message, "gh") {
				t.Errorf("DELETE %s message = %q, want it to name the tool", path, env.Message)
			}
			assertCachePolicy(t, rec, atCommit, noStorePolicy)
		})
	}
	if inv, err := e.Inventory(); err != nil {
		t.Fatal(err)
	} else if !slices.ContainsFunc(inv.Tools, func(ti toolbelt.ToolInfo) bool { return ti.Name == "gh" }) {
		t.Error("the refused removals still deleted the row")
	}
}

// TestCachePolicy_SuccessfulCancel covers httpserver.OK, the one writer
// class the table above cannot reach without a job actually queued.
func TestCachePolicy_SuccessfulCancel(t *testing.T) {
	e, h := newHandler(t)
	job, err := e.Add(t.Context(), &toolbelt.AddRequest{
		Name: "stalled", Source: "manual", Version: "1",
		Install: `sleep 3 && printf "#!/bin/sh\nexit 0\n" > "$BIN/stalled" && chmod 755 "$BIN/stalled"`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if job == nil {
		t.Fatal("add enqueued no job to cancel")
	}
	rec, atCommit := serve(t, h, http.MethodPost, "/api/tools/jobs/"+job.ID+"/cancel", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	assertCachePolicy(t, rec, atCommit, noStorePolicy)
}

// TestCachePolicy_WrapperValueWins pins the documented precedence: a
// Cache-Control an outer middleware already stated is left exactly as
// it is — stricter or weaker — and never joined by a second value. The
// package cannot rank directives without parsing them, so it treats any
// stated policy as deliberate.
func TestCachePolicy_WrapperValueWins(t *testing.T) {
	_, h := newHandler(t)
	cases := map[string]string{
		"a stricter wrapper policy survives intact":   "no-store, no-cache, must-revalidate, private",
		"a weaker one is the documented escape hatch": "public, max-age=300",
		"an identical value is not duplicated":        noStorePolicy,
	}
	for name, outer := range cases {
		t.Run(name, func(t *testing.T) {
			wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(cacheControlHeader, outer)
				h.ServeHTTP(w, r)
			})
			rec, atCommit := serve(t, wrapped, http.MethodGet, "/api/tools", "")
			assertCachePolicy(t, rec, atCommit, outer)
		})
	}
}

// newServerWithCatalog is newServer plus a compiled catalog on disk,
// which is what makes a search return anything at all: the bare fixture
// has no CatalogPath, so both corpora are empty and a search test would
// pass against an unwired route.
func newServerWithCatalog(t *testing.T, doc string) (*toolbelt.Engine, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "tool-catalog.json")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	e, err := toolbelt.New(&toolbelt.Config{
		ConfigDir:   dir,
		ToolsDir:    filepath.Join(dir, "tools"),
		CatalogPath: path,
		Logger:      slog.Default(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	h := Handler(e, "/api/tools")
	mux := http.NewServeMux()
	mux.Handle("/api/tools", h)
	mux.Handle("/api/tools/", h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return e, srv
}

// catalogHits drops the Debian packages from a reply: which ones match
// depends on the package list of the host running the test.
func catalogHits(results []SearchHit) []SearchHit {
	return slices.DeleteFunc(slices.Clone(results), func(h SearchHit) bool { return h.Apt })
}

// TestRoutes_SearchHidesUnavailableUnlessAsked covers both sides of the
// toggle. Hidden is the default because a dialog offering installs has no
// use for a row it cannot act on; the opt-in exists because an agent
// reading this API would rather be told a tool is known and why it cannot
// be installed than get an empty result and conclude it does not exist.
func TestRoutes_SearchHidesUnavailableUnlessAsked(t *testing.T) {
	const doc = `{"entries":{"pyright":{"name":"pyright","source":"npm:pyright","description":"Python LSP"}},` +
		`"unavailable":{"python":{"name":"python","description":"python language","reason":"core:python"}}}`
	_, srv := newServerWithCatalog(t, doc)

	// Default: installable only.
	var hidden SearchResponse
	if code := call(t, srv, http.MethodGet, "/api/tools/search?q=python", "", &hidden); code != http.StatusOK {
		t.Fatalf("search status = %d, want 200", code)
	}
	hiddenHits := catalogHits(hidden.Results)
	if len(hiddenHits) != 1 {
		t.Fatalf("default search returned %d catalog results, want 1: %+v", len(hiddenHits), hiddenHits)
	}
	if hiddenHits[0].Name != "pyright" {
		t.Errorf("default search returned %q, want the installable pyright", hiddenHits[0].Name)
	}

	// Opt in: the uninstallable block is appended after the installable one.
	var shown SearchResponse
	if code := call(t, srv, http.MethodGet, "/api/tools/search?q=python&unavailable=1", "", &shown); code != http.StatusOK {
		t.Fatalf("opt-in search status = %d, want 200", code)
	}
	shownHits := catalogHits(shown.Results)
	if len(shownHits) != 2 {
		t.Fatalf("opt-in search returned %d catalog results, want 2: %+v", len(shownHits), shownHits)
	}
	if shownHits[0].Name != "pyright" || shownHits[0].Unavailable {
		t.Errorf("first result = %+v, want the installable pyright", shownHits[0])
	}
	if shownHits[0].Reason != "" {
		t.Errorf("an installable hit carries a reason: %q", shownHits[0].Reason)
	}
	got := shownHits[1]
	if got.Name != "python" || !got.Unavailable {
		t.Fatalf("second result = %+v, want the unavailable python", got)
	}
	if got.Reason != "core:python" {
		t.Errorf("reason = %q, want %q", got.Reason, "core:python")
	}
	if got.Source != "" {
		t.Errorf("an unavailable hit carries a source %q, which a client would try to install", got.Source)
	}
}

// probeCatalogDoc is a compiled catalog whose every entry matches the
// query "zqx" by name prefix (and nothing in a Debian package list does):
// installable zqx-01.. and unavailable zqx-u01...
func probeCatalogDoc(installable, unavailable int) string {
	entries := make([]string, 0, installable)
	for i := 1; i <= installable; i++ {
		name := fmt.Sprintf("zqx-%02d", i)
		entries = append(entries, fmt.Sprintf(`%q:{"name":%q,"source":"npm:%s"}`, name, name, name))
	}
	unavail := make([]string, 0, unavailable)
	for i := 1; i <= unavailable; i++ {
		name := fmt.Sprintf("zqx-u%02d", i)
		unavail = append(unavail, fmt.Sprintf(`%q:{"name":%q,"reason":"core:%s"}`, name, name, name))
	}
	return `{"entries":{` + strings.Join(entries, ",") + `},"unavailable":{` + strings.Join(unavail, ",") + `}}`
}

// TestRoutes_SearchReportsTheCutAfterTheInstalledFilter pins the wire
// meaning of truncated: a block in Results matched more rows than the
// reply carries. The count is taken after the manifest filter, so a
// reply holding every row the user can see is never flagged, and it is
// taken only over the blocks the reply holds, so the unavailable block
// sets it only when the caller asked for that block.
func TestRoutes_SearchReportsTheCutAfterTheInstalledFilter(t *testing.T) {
	cases := []struct {
		name          string
		doc           string
		installed     string
		path          string
		wantRows      int
		wantMatched   toolbelt.Count
		wantTruncated bool
	}{
		{
			name:        "25_matched_one_installed",
			doc:         probeCatalogDoc(25, 0),
			installed:   "zqx-01",
			path:        "/api/tools/search?q=zqx",
			wantRows:    24,
			wantMatched: 24,
		},
		{
			name:          "27_matched_one_installed",
			doc:           probeCatalogDoc(27, 0),
			installed:     "zqx-01",
			path:          "/api/tools/search?q=zqx",
			wantRows:      25,
			wantMatched:   26,
			wantTruncated: true,
		},
		{
			name:          "26_unavailable_asked",
			doc:           probeCatalogDoc(0, 26),
			path:          "/api/tools/search?q=zqx&unavailable=1",
			wantRows:      25,
			wantMatched:   26,
			wantTruncated: true,
		},
		{
			name:     "26_unavailable_unasked",
			doc:      probeCatalogDoc(0, 26),
			path:     "/api/tools/search?q=zqx",
			wantRows: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, srv := newServerWithCatalog(t, tc.doc)
			if tc.installed != "" {
				if _, err := e.Add(t.Context(), &toolbelt.AddRequest{Name: tc.installed, Disabled: true}); err != nil {
					t.Fatalf("Add(%s): %v", tc.installed, err)
				}
			}
			var sr SearchResponse
			if code := call(t, srv, http.MethodGet, tc.path, "", &sr); code != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", tc.path, code)
			}
			if len(sr.Results) != tc.wantRows || sr.Truncated != tc.wantTruncated {
				t.Errorf("GET %s = %d rows, truncated %v; want %d rows, truncated %v",
					tc.path, len(sr.Results), sr.Truncated, tc.wantRows, tc.wantTruncated)
			}
			// The denominator of the cut, over the same blocks Truncated is
			// judged over: without it a client states a cut it cannot size.
			if sr.Matched != tc.wantMatched {
				t.Errorf("GET %s matched = %d, want %d", tc.path, sr.Matched, tc.wantMatched)
			}
			for i := range sr.Results {
				if sr.Results[i].Name == tc.installed {
					t.Errorf("GET %s offers %q, which the manifest already holds", tc.path, tc.installed)
				}
			}
		})
	}
}

// TestSearchWantsUnavailable covers the parameter's spellings. A bare
// `?unavailable` is a yes: a caller who writes it plainly means it, and
// answering with silence would be the unhelpful reading.
func TestSearchWantsUnavailable(t *testing.T) {
	cases := map[string]bool{
		"":                   false,
		"?q=x":               false,
		"?q=x&unavailable":   true,
		"?q=x&unavailable=":  true,
		"?unavailable=1":     true,
		"?unavailable=true":  true,
		"?unavailable=yes":   true,
		"?unavailable=on":    true,
		"?unavailable=0":     false,
		"?unavailable=false": false,
		"?unavailable=no":    false,
	}
	for query, want := range cases {
		t.Run(query, func(t *testing.T) {
			r, err := http.NewRequest(http.MethodGet, "/api/tools/search"+query, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := searchWantsUnavailable(r); got != want {
				t.Errorf("searchWantsUnavailable(%q) = %v, want %v", query, got, want)
			}
		})
	}
}

// TestSearchHit_OmitsTheNewFieldsForAnInstallableEntry keeps the wire
// backward-compatible: a client predating the pair must see the same
// bytes it always did, which is what `omitempty` buys and what a future
// edit changing either tag would silently break.
func TestSearchHit_OmitsTheNewFieldsForAnInstallableEntry(t *testing.T) {
	b, err := json.Marshal(SearchHit{Name: "ripgrep", Source: "aqua:BurntSushi/ripgrep"})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); strings.Contains(got, "unavailable") || strings.Contains(got, "reason") {
		t.Errorf("installable hit serialised the new fields: %s", got)
	}
}

// TestSearchResponse_OmitsTheAdditiveFieldsWithNothingToSay keeps the
// reply's additive pair honest. A client must be able to read an absent
// apt_state as "this engine does not say" and an absent matched as "no
// denominator", which is also what it gets from an engine predating them;
// a tag edit dropping either omitempty would publish "no state" and "0
// matched" as facts instead.
func TestSearchResponse_OmitsTheAdditiveFieldsWithNothingToSay(t *testing.T) {
	b, err := json.Marshal(SearchResponse{Results: []SearchHit{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"apt_state", "matched"} {
		if strings.Contains(string(b), field) {
			t.Errorf("a reply with nothing to say serialised %q: %s", field, b)
		}
	}
	for _, field := range []string{"results", "apt_available", "truncated"} {
		if !strings.Contains(string(b), field) {
			t.Errorf("the reply dropped %q, which the wire has always carried: %s", field, b)
		}
	}
}

// TestRoutes_SearchStatesWhyTheAptCorpusDidNotAnswer pins the projection
// of the engine's three-valued answer plus the agreement a client falling
// back to the bool depends on. WHICH state this host is in is not
// assertable here — apt needs root, so a runner and a container disagree
// legitimately — so what is pinned is that a state is always stated and
// that the two fields cannot contradict each other.
func TestRoutes_SearchStatesWhyTheAptCorpusDidNotAnswer(t *testing.T) {
	_, srv := newServerWithCatalog(t, probeCatalogDoc(1, 0))
	var sr SearchResponse
	if code := call(t, srv, http.MethodGet, "/api/tools/search?q=zqx", "", &sr); code != http.StatusOK {
		t.Fatalf("search = %d, want 200", code)
	}
	switch toolbelt.AptState(sr.AptState) {
	case toolbelt.AptStateUnavailable, toolbelt.AptStateIndexing, toolbelt.AptStateAvailable:
	default:
		t.Fatalf("apt_state = %q, want one of the three states", sr.AptState)
	}
	if sr.AptAvailable != (toolbelt.AptState(sr.AptState) == toolbelt.AptStateAvailable) {
		t.Errorf("apt_available = %v beside apt_state %q: the bool must be the state narrowed",
			sr.AptAvailable, sr.AptState)
	}
	reasons := []string{
		"",
		"apt packages need a Debian-derived image with apt-get",
		"apt packages need the container to run as root",
	}
	if unavailable := toolbelt.AptState(sr.AptState) == toolbelt.AptStateUnavailable; sr.AptReason == "" == unavailable || !slices.Contains(reasons, sr.AptReason) {
		t.Errorf("apt_reason = %q beside apt_state %q, want one of %q exactly when unavailable", sr.AptReason, sr.AptState, reasons[1:])
	}
}

// TestSearchReply_ListsAptPackagesAsUnavailableOnlyWhenAsked: where apt
// cannot install, the reply states why, and the packages from the list on
// disk join the opt-in unavailable block flagged with that reason, counted in
// matched and in the cut.
func TestSearchReply_ListsAptPackagesAsUnavailableOnlyWhenAsked(t *testing.T) {
	const reason = "apt packages need the container to run as root"
	sc := toolbelt.SearchCounts{
		AptState:  toolbelt.AptStateUnavailable,
		AptReason: reason,
		AptUnavailable: []toolbelt.AptHit{
			{Name: "jq", Description: "lightweight and flexible command-line JSON processor"},
			{Name: "jo", Description: "JSON output from a shell"},
		},
		AptUnavailableMatched: 3,
	}
	cases := []struct {
		name          string
		wantNames     []string
		wantMatched   toolbelt.Count
		asked         bool
		wantTruncated bool
	}{
		{name: "asked", asked: true, wantNames: []string{"jq", "jo"}, wantMatched: 3, wantTruncated: true},
		{name: "not asked", wantNames: []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := searchReply(&sc, "j", tc.asked)

			if got.AptState != "unavailable" || got.AptReason != reason || got.AptAvailable {
				t.Errorf("apt_state = %q, apt_reason = %q, apt_available = %v; want unavailable, %q, false",
					got.AptState, got.AptReason, got.AptAvailable, reason)
			}
			names := make([]string, 0, len(got.Results))
			for i, h := range got.Results {
				names = append(names, h.Name)
				if h.Source != "apt:"+h.Name || !h.Apt || !h.Unavailable || h.Reason != reason || h.Version != "" {
					t.Errorf("hit %+v, want apt:%s, apt and unavailable with reason %q and no version", h, h.Name, reason)
				}
				if i < len(sc.AptUnavailable) && h.Description != sc.AptUnavailable[i].Description {
					t.Errorf("hit %d description = %q, want %q", i, h.Description, sc.AptUnavailable[i].Description)
				}
			}
			if !slices.Equal(names, tc.wantNames) {
				t.Errorf("results = %v, want %v", names, tc.wantNames)
			}
			if got.Matched != tc.wantMatched || got.Truncated != tc.wantTruncated {
				t.Errorf("matched = %d, truncated = %v; want %d, %v", got.Matched, got.Truncated, tc.wantMatched, tc.wantTruncated)
			}
		})
	}
}

// TestMergeSearchHits_RanksNameHitsAboveDescriptionHits pins mergeSearchHits'
// score-based ordering across both corpora (see its doc comment for the
// concatenation defect this guards). A unit test rather than a route
// test because apt needs root, which would skip on every CI runner.
func TestMergeSearchHits_RanksNameHitsAboveDescriptionHits(t *testing.T) {
	catalog := []toolbelt.CatalogEntry{
		{Name: "jc", Source: "aqua:kellyjonbrazil/jc", Description: "CLI tool and python library"},
		{Name: "ruff", Source: "aqua:astral-sh/ruff", Description: "An extremely fast Python linter"},
		{Name: "rg", Source: "aqua:BurntSushi/ripgrep", Aliases: []string{"pythonish"}},
	}
	apt := []toolbelt.AptHit{
		{Name: "python3-gi", Description: "Python 3 bindings", Candidate: "3.50.0-4"},
		{Name: "python3", Description: "interactive high-level language", Candidate: "3.13.5-1"},
	}

	got := mergeSearchHits(catalog, apt, "python")
	names := make([]string, 0, len(got))
	for i := range got {
		names = append(names, got[i].Name)
	}
	// python3 (name exact-prefix, shortest) then python3-gi (same tier,
	// longer name), then the alias hit, then the two description hits by
	// the same length tie-break.
	want := []string{"python3", "python3-gi", "rg", "jc", "ruff"}
	if !slices.Equal(names, want) {
		t.Errorf("merged order = %v, want %v", names, want)
	}
}

// TestMergeSearchHits_StatesWhichFieldMatched covers the one ranking fact
// a client cannot re-derive: aliases are not projected onto the wire, so
// without this a hit on an alias is indistinguishable from a description
// match.
func TestMergeSearchHits_StatesWhichFieldMatched(t *testing.T) {
	catalog := []toolbelt.CatalogEntry{
		{Name: "ripgrep", Source: "aqua:BurntSushi/ripgrep", Aliases: []string{"rg"}},
		{Name: "jc", Source: "aqua:kellyjonbrazil/jc", Description: "converts rg output"},
	}
	got := mergeSearchHits(catalog, nil, "rg")
	kinds := map[string]string{}
	for i := range got {
		kinds[got[i].Name] = got[i].Match
	}
	if kinds["ripgrep"] != string(toolbelt.MatchAlias) {
		t.Errorf("ripgrep matched %q, want %q", kinds["ripgrep"], toolbelt.MatchAlias)
	}
	if kinds["jc"] != string(toolbelt.MatchDescription) {
		t.Errorf("jc matched %q, want %q", kinds["jc"], toolbelt.MatchDescription)
	}
}

// TestMergeSearchHits_KeepsTheFeaturedOrderForAnEmptyQuery guards the one
// case the sort must not touch. An empty query selects the featured set,
// which Catalog.Featured sorts by name; scoring it yields 0 for every
// entry, so sorting would re-order it by the length tie-break instead.
func TestMergeSearchHits_KeepsTheFeaturedOrderForAnEmptyQuery(t *testing.T) {
	catalog := []toolbelt.CatalogEntry{
		{Name: "golangci-lint", Source: "aqua:golangci/golangci-lint"},
		{Name: "node", Source: "aqua:nodejs/node"},
		{Name: "uv", Source: "aqua:astral-sh/uv"},
	}
	got := mergeSearchHits(catalog, nil, "")
	names := make([]string, 0, len(got))
	for i := range got {
		names = append(names, got[i].Name)
	}
	want := []string{"golangci-lint", "node", "uv"}
	if !slices.Equal(names, want) {
		t.Errorf("featured order = %v, want %v (the by-name order Featured produced)", names, want)
	}
	if got[0].Match != "" {
		t.Errorf("an empty query stamped a match kind %q; nothing was matched", got[0].Match)
	}
}

// forgeReader is a toolbelt.ForgeReader whose every read answers err.
type forgeReader struct{ err error }

func (f forgeReader) LatestRelease(context.Context, forgeapi.RepoRef) (forgeapi.Release, error) {
	return forgeapi.Release{}, f.err
}

func (f forgeReader) ReleaseByTag(context.Context, forgeapi.RepoRef, string) (forgeapi.Release, error) {
	return forgeapi.Release{}, f.err
}

func (f forgeReader) ListReleases(context.Context, forgeapi.RepoRef, ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Release], error) {
	return forgeapi.Page[forgeapi.Release]{}, f.err
}

func (f forgeReader) ListTags(context.Context, forgeapi.RepoRef, ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Tag], error) {
	return forgeapi.Page[forgeapi.Tag]{}, f.err
}

// rateLimitedServer serves an engine whose every GitHub read is refused for
// a spent anonymous budget resetting at reset. The refusal comes from the
// app's reader, so no request leaves the process.
func rateLimitedServer(t *testing.T, reset time.Time) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	e, err := toolbelt.New(&toolbelt.Config{
		ConfigDir: dir,
		ToolsDir:  dir + "/tools",
		Logger:    slog.Default(),
		GitHub: forgeReader{err: &forgeapi.Error{
			Op: "LatestRelease", Family: forgeapi.FamilyGitHub, Status: http.StatusForbidden, Anonymous: true,
			Kind: forgeapi.KindRateLimited, Retryable: true, Remaining: 0, Reset: reset,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	h := Handler(e, "/api/tools")
	mux := http.NewServeMux()
	mux.Handle("/api/tools", h)
	mux.Handle("/api/tools/", h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestJobsRoute_RateLimitedJobCarriesTheCode(t *testing.T) {
	reset := time.Date(2026, 10, 5, 9, 30, 0, 0, time.UTC)
	srv := rateLimitedServer(t, reset)

	var jr JobResponse
	body := `{"name":"r","source":"release:github/o/r","version":"v1.0.0"}`
	if code := call(t, srv, http.MethodPost, "/api/tools", body, &jr); code != http.StatusAccepted || jr.Job == nil {
		t.Fatalf("POST /api/tools %s = %d (job %v), want 202 with a job", body, code, jr.Job)
	}
	j := finishedJobJSON(t, srv, jr.Job.ID)

	var code string
	_ = json.Unmarshal(j["error_code"], &code)
	if code != "forge_rate_limited" {
		t.Errorf("job %s error_code = %s, want %q", jr.Job.ID, j["error_code"], "forge_rate_limited")
	}
	want := fmt.Sprintf(`{"family":"github","reset_at":%d,"authenticated":false}`, reset.UnixMilli())
	if got := string(j["rate_limit"]); got != want {
		t.Errorf("job %s rate_limit = %s, want %s", jr.Job.ID, got, want)
	}
}

// finishedJobJSON polls the jobs route until the named job is in recent
// history, returning its raw JSON fields.
func finishedJobJSON(t *testing.T, srv *httptest.Server, jobID string) map[string]json.RawMessage {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var raw struct {
			Recent []map[string]json.RawMessage `json:"recent"`
		}
		call(t, srv, http.MethodGet, "/api/tools/jobs", "", &raw)
		for _, j := range raw.Recent {
			var id string
			if err := json.Unmarshal(j["id"], &id); err == nil && id == jobID {
				return j
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("GET /api/tools/jobs: job %s never finished", jobID)
	return nil
}

func TestAddRoute_RateLimitIsCoded(t *testing.T) {
	reset := time.Date(2026, 10, 5, 9, 30, 0, 0, time.UTC)
	srv := rateLimitedServer(t, reset)

	var got map[string]json.RawMessage
	body := `{"name":"r","source":"release:github/o/r"}`
	status := call(t, srv, http.MethodPost, "/api/tools", body, &got)
	if status != http.StatusServiceUnavailable {
		t.Errorf("POST /api/tools %s = %d, want %d", body, status, http.StatusServiceUnavailable)
	}
	if code := string(got["code"]); code != `"forge_rate_limited"` {
		t.Errorf("POST /api/tools code = %s, want %q", code, "forge_rate_limited")
	}
	want := fmt.Sprintf(`{"family":"github","reset_at":%d,"authenticated":false}`, reset.UnixMilli())
	if rl := string(got["rate_limit"]); rl != want {
		t.Errorf("POST /api/tools rate_limit = %s, want %s", rl, want)
	}
}

// silentGitHub answers nothing until the caller gives up.
type silentGitHub struct{ toolbelt.ForgeReader }

func (silentGitHub) LatestRelease(ctx context.Context, _ forgeapi.RepoRef) (forgeapi.Release, error) {
	<-ctx.Done()
	return forgeapi.Release{}, ctx.Err()
}

// Whoever adds a tool whose maker does not answer has to read why, before a proxy in
// front of the app cuts the call off.
func TestAddRoute_AnswersBeforeAProxyGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		e, err := toolbelt.New(&toolbelt.Config{ConfigDir: dir, ToolsDir: dir + "/tools", GitHub: silentGitHub{}, Logger: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatal(err)
		}
		defer shutdownForTest(t, e)
		began := time.Now()
		rec, _ := serve(t, Handler(e, "/api/tools"), http.MethodPost, "/api/tools", `{"name":"r","source":"release:github/o/r"}`)
		if took := time.Since(began); took < 40*time.Second || took > 50*time.Second {
			t.Errorf("answered after %s, want after about 45s", took)
		}
		if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), `"tool_upstream_failed"`) || !strings.Contains(rec.Body.String(), "timed out") {
			t.Errorf("POST /api/tools = %d %s, want 502 tool_upstream_failed that says it took too long", rec.Code, rec.Body.String())
		}
		if inv, err := e.Inventory(); err != nil || len(inv.Tools) != 0 {
			t.Errorf("Inventory = %+v, %v, want nothing added", inv, err)
		}
	})
}

// TestWriteEngineError_RateLimitStatesRetryAfter pins the 503's Retry-After,
// on a fake clock: the wait until a future reset_at, and none when the limit
// names no time.
func TestWriteEngineError_RateLimitStatesRetryAfter(t *testing.T) {
	for name, tc := range map[string]struct {
		wait time.Duration
		want string
	}{
		"a reset 90 seconds away": {wait: 90 * time.Second, want: "90"},
		"a spent budget, no time": {},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				limit := &forgeapi.Error{Kind: forgeapi.KindRateLimited, Family: forgeapi.FamilyGitHub, Remaining: 0}
				if tc.wait > 0 {
					limit.Reset = time.Now().Add(tc.wait)
				}
				rec := httptest.NewRecorder()
				newRouteServer(nil, nil).writeEngineError(rec, httptest.NewRequest(http.MethodPost, "/api/tools", http.NoBody), limit)
				var body struct {
					RateLimit map[string]json.RawMessage `json:"rate_limit"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("writeEngineError = %d %s, want a 503", rec.Code, rec.Body.String())
				}
				_, resetAt := body.RateLimit["reset_at"]
				if got := rec.Header().Get("Retry-After"); got != tc.want || resetAt != (tc.wait > 0) {
					t.Errorf("Retry-After = %q with reset_at present %v, want %q with %v", got, resetAt, tc.want, tc.wait > 0)
				}
			})
		})
	}
}

func TestPatchRoute_VersionArgs(t *testing.T) {
	dir := t.TempDir()
	e, err := toolbelt.New(&toolbelt.Config{ConfigDir: dir, ToolsDir: dir + "/tools", Logger: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	if _, err := e.Add(t.Context(), &toolbelt.AddRequest{Name: "m", Source: "manual", Version: "1", Disabled: true}); err != nil {
		t.Fatalf("Setup: add m: %v", err)
	}
	h := Handler(e, "/api/tools")

	rec, _ := serve(t, h, http.MethodPatch, "/api/tools/m", `{"version_args":["version"]}`)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("PATCH version_args = %d, want 202 (body %s)", rec.Code, rec.Body.String())
	}
	data, err := os.ReadFile(filepath.Join(dir, "tools.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Tools map[string]struct {
			VersionArgs []string `json:"version_args"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if got := m.Tools["m"].VersionArgs; !slices.Equal(got, []string{"version"}) {
		t.Errorf("tools.json version_args = %q, want [version]", got)
	}

	rec, _ = serve(t, h, http.MethodPatch, "/api/tools/m", `{"version_args":["a\u0000b"]}`)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "NUL") || !strings.Contains(rec.Body.String(), `"code":"bad_request"`) {
		t.Errorf("PATCH NUL version_args = %d %s, want 400 bad_request naming the NUL", rec.Code, rec.Body.String())
	}
}

// The extended refusals carry the standard envelope's four fields beside
// their own, and the body's request_id is the X-Request-ID header.
func TestWriteEngineError_ExtendedEnvelopesCarryRequestID(t *testing.T) {
	cases := map[string]struct {
		err    error
		status int
		code   string
		extra  string
	}{
		"dependents": {&toolbelt.DependentsError{Dependents: []string{"dep"}}, http.StatusConflict, "tool_has_dependents", "dependents"},
		"rate limit": {&forgeapi.Error{Kind: forgeapi.KindRateLimited, Family: forgeapi.FamilyGitHub}, http.StatusServiceUnavailable, toolbelt.ErrorCodeForgeRateLimited, "rate_limit"},
		"essential":  {fmt.Errorf("wrapped: %w", &toolbelt.EssentialError{Tool: "base", Dependent: "top"}), http.StatusConflict, "tool_essential", "dependent"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			newRouteServer(nil, nil).writeEngineError(rec, httptest.NewRequest(http.MethodDelete, "/api/tools/x", http.NoBody), tc.err)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode %s: %v", rec.Body.String(), err)
			}
			for _, key := range []string{"code", "message", "remediation", "request_id", tc.extra} {
				if _, ok := body[key]; !ok {
					t.Errorf("body %s lacks %q", rec.Body.String(), key)
				}
			}
			if _, old := body["error"]; old {
				t.Errorf("body %s still carries the v1 error key", rec.Body.String())
			}
			var id string
			if err := json.Unmarshal(body["request_id"], &id); err != nil || id == "" || id != rec.Header().Get("X-Request-ID") {
				t.Errorf("request_id = %q, X-Request-ID = %q, want one non-empty id", id, rec.Header().Get("X-Request-ID"))
			}
		})
	}
}

// TestAddRoute_ForgeReaderErrorIsNotEchoed keeps an app reader's own text out
// of the 400 an Add answers when the reader fails.
func TestAddRoute_ForgeReaderErrorIsNotEchoed(t *testing.T) {
	const marker = "MARKER-vault/team/gh"
	dir := t.TempDir()
	e, err := toolbelt.New(&toolbelt.Config{
		ConfigDir: dir,
		ToolsDir:  dir + "/tools",
		Logger:    slog.Default(),
		GitHub:    forgeReader{err: errors.New("credential lookup failed for " + marker)},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	rec, _ := serve(t, Handler(e, "/api/tools"), http.MethodPost, "/api/tools", `{"name":"r","source":"release:github/o/r"}`)
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), marker) ||
		!strings.Contains(rec.Body.String(), "GitHub read failed") {
		t.Errorf("POST /api/tools = %d %s, want 400 with the fixed reader text and no part of the reader's", rec.Code, rec.Body.String())
	}
}

// An apt refusal answers its own code with the reason as its message, which does
// not name the library.
func TestWriteEngineError_AptUnavailable(t *testing.T) {
	rec := httptest.NewRecorder()
	err := fmt.Errorf("jq: resolve latest version: %w", toolbelt.ErrAptUnavailable)
	newRouteServer(nil, nil).writeEngineError(rec, httptest.NewRequest(http.MethodPost, "/api/tools", http.NoBody), err)
	var body httpserver.ErrorResponse
	if jerr := json.Unmarshal(rec.Body.Bytes(), &body); jerr != nil || rec.Code != http.StatusConflict ||
		body.Code != toolbelt.ErrorCodeAptUnavailable || body.Message != "jq: resolve latest version: apt is unavailable" || body.Remediation == "" {
		t.Errorf("apt unavailable = %d %s, want 409 %s with the reason and a remediation", rec.Code, rec.Body.String(), toolbelt.ErrorCodeAptUnavailable)
	}
}

// A tools.json the engine refuses is the person's to fix, so a change over it
// is 400 naming the file; a store fault is 500, logged by request id and
// reason with no server path.
func TestManifestFailures_InvalidIs400AFaultIs500(t *testing.T) {
	dir := t.TempDir()
	e, err := toolbelt.New(&toolbelt.Config{ConfigDir: dir, ToolsDir: dir + "/tools", Logger: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	manifest := filepath.Join(dir, "tools.json")
	var logs bytes.Buffer
	h := httpserver.Chain(Handler(e, "/api/tools"), httpserver.Logging(httpserver.WithLogger(slog.New(slog.NewTextHandler(&logs, nil)))))
	add := `{"name":"t","source":"manual","install":"true","version":"1"}`
	invalid := func() error {
		return errors.Join(os.RemoveAll(manifest), os.WriteFile(manifest, []byte("{not json"), 0o600))
	}
	fault := func() error { return errors.Join(os.RemoveAll(manifest), os.Mkdir(manifest, 0o700)) }
	cases := []struct {
		name, method, path, body, code string
		breakFile                      func() error
		status                         int
	}{
		{
			name: "invalid add", method: http.MethodPost, path: "/api/tools", body: add, code: "tool_manifest_invalid", status: http.StatusBadRequest,
			breakFile: invalid,
		},
		{
			name: "invalid patch", method: http.MethodPatch, path: "/api/tools/t", body: `{"description":"d"}`, code: "tool_manifest_invalid", status: http.StatusBadRequest,
			breakFile: invalid,
		},
		{
			name: "fault add", method: http.MethodPost, path: "/api/tools", body: add, code: "internal_error", status: http.StatusInternalServerError,
			breakFile: fault,
		},
		{
			name: "fault patch", method: http.MethodPatch, path: "/api/tools/t", body: `{"description":"d"}`, code: "internal_error", status: http.StatusInternalServerError,
			breakFile: fault,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.breakFile(); err != nil {
				t.Fatal(err)
			}
			logs.Reset()
			rec, _ := serve(t, h, tc.method, tc.path, tc.body)
			var body httpserver.ErrorResponse
			if jerr := json.Unmarshal(rec.Body.Bytes(), &body); jerr != nil || rec.Code != tc.status || body.Code != errcode.Code(tc.code) {
				t.Errorf("%s %s = %d %s, want %d %s", tc.method, tc.path, rec.Code, rec.Body.String(), tc.status, tc.code)
			}
			if strings.Contains(rec.Body.String(), dir) {
				t.Errorf("body %s names the config dir", rec.Body.String())
			}
			if tc.status == http.StatusBadRequest && !strings.Contains(body.Message, "tools.json on disk is invalid: parse:") {
				t.Errorf("message %q does not name the file and the parse error", body.Message)
			}
			if tc.status == http.StatusInternalServerError {
				if line := logs.String(); !strings.Contains(line, "reason=") || !strings.Contains(line, "request_id="+body.RequestID) || strings.Contains(line, dir) {
					t.Errorf("access line %q lacks the reason or request id %q, or names the config dir", line, body.RequestID)
				}
			}
		})
	}
}

// A store fault is logged by its operating-system reason, never its text, on
// both routes that log one: a merge over tools.json, whose error names
// ConfigDir/tools.json, and the inventory, here failing on the state file.
func TestStoreFaultLogsTheReasonNotThePath(t *testing.T) {
	add := `{"name":"t","source":"manual","install":"true","version":"1"}`
	cases := []struct {
		name, file, method, body string
		code                     errcode.Code
	}{
		{name: "add over tools.json", file: "tools.json", method: http.MethodPost, body: add, code: "internal_error"},
		{name: "inventory over the state file", file: "tools-state.json", method: http.MethodGet, code: errcode.Code(codeInventoryFailed.Code)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			e, err := toolbelt.New(&toolbelt.Config{ConfigDir: dir, ToolsDir: dir + "/tools", Logger: slog.Default()})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { shutdownForTest(t, e) })
			file := filepath.Join(dir, tc.file)
			if err := errors.Join(os.RemoveAll(file), os.Symlink(tc.file, file)); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			h := httpserver.Chain(Handler(e, "/api/tools"), httpserver.Logging(httpserver.WithLogger(slog.New(slog.NewTextHandler(&logs, nil)))))
			rec, _ := serve(t, h, tc.method, "/api/tools", tc.body)
			var body httpserver.ErrorResponse
			if jerr := json.Unmarshal(rec.Body.Bytes(), &body); jerr != nil || rec.Code != http.StatusInternalServerError || body.Code != tc.code {
				t.Fatalf("%s /api/tools = %d %s, want 500 %s", tc.method, rec.Code, rec.Body.String(), tc.code)
			}
			line := logs.String()
			if !strings.Contains(line, `reason="too many levels of symbolic links"`) || strings.Contains(line, dir) {
				t.Errorf("access line %q lacks the reason or names the config dir %q", line, dir)
			}
		})
	}
}

// TestAddRoute_UpstreamFailureIs502 pins that an engine error carrying
// ErrUpstream answers 502 tool_upstream_failed, and that an add whose own
// forge reader or proxy function fails stays a 400. Neither case reaches the
// network.
func TestAddRoute_UpstreamFailureIs502(t *testing.T) {
	t.Run("an upstream failure", func(t *testing.T) {
		rec := httptest.NewRecorder()
		s := newRouteServer(nil, nil)
		s.writeEngineError(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/tools", http.NoBody),
			fmt.Errorf("r: resolve latest version: %w", toolbelt.ErrUpstream))
		var env struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || rec.Code != http.StatusBadGateway || env.Code != "tool_upstream_failed" {
			t.Errorf("writeEngineError(ErrUpstream) = %d %s, want 502 tool_upstream_failed", rec.Code, rec.Body.String())
		}
	})
	t.Run("an upstream refusal no retry clears", func(t *testing.T) {
		rec := httptest.NewRecorder()
		s := newRouteServer(nil, nil)
		s.writeEngineError(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/tools", http.NoBody),
			fmt.Errorf("r: resolve latest version: %w", toolbelt.ErrUpstreamRefused))
		var env struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || rec.Code != http.StatusBadGateway || env.Code != "tool_upstream_refused" {
			t.Errorf("writeEngineError(ErrUpstreamRefused) = %d %s, want 502 tool_upstream_refused", rec.Code, rec.Body.String())
		}
	})
	for name, cfg := range map[string]func(*toolbelt.Config){
		"the proxy function fails": func(c *toolbelt.Config) {
			c.Proxy = func(*http.Request) (*url.URL, error) { return nil, errors.New("no proxy") }
		},
		"the reader fails": func(c *toolbelt.Config) {
			c.GitHub = forgeReader{err: errors.New("vault sealed")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			c := &toolbelt.Config{ConfigDir: dir, ToolsDir: dir + "/tools", Logger: slog.Default()}
			cfg(c)
			e, err := toolbelt.New(c)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { shutdownForTest(t, e) })
			rec, _ := serve(t, Handler(e, "/api/tools"), http.MethodPost, "/api/tools", `{"name":"r","source":"release:github/o/r"}`)
			var env struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || rec.Code != http.StatusBadRequest || env.Code != "bad_request" {
				t.Errorf("POST /api/tools = %d %s, want 400 bad_request", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestAddRoute_AReaderSentinelDoesNotDecideTheCode pins that a forge read's
// code is the engine's class of it: a sentinel inside the reader's own error
// does not change it, and errors.Is still finds it for a Go caller.
func TestAddRoute_AReaderSentinelDoesNotDecideTheCode(t *testing.T) {
	dir := t.TempDir()
	e, err := toolbelt.New(&toolbelt.Config{
		ConfigDir: dir,
		ToolsDir:  dir + "/tools",
		Logger:    slog.New(slog.DiscardHandler),
		GitHub: forgeReader{err: &forgeapi.Error{
			Op: "LatestRelease", Family: forgeapi.FamilyGitHub, Status: http.StatusNotFound, Kind: forgeapi.KindNotFound, Refusal: toolbelt.ErrUpstream,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	rec, _ := serve(t, Handler(e, "/api/tools"), http.MethodPost, "/api/tools", `{"name":"r","source":"release:github/o/r"}`)
	var body httpserver.ErrorResponse
	if jerr := json.Unmarshal(rec.Body.Bytes(), &body); jerr != nil || rec.Code != http.StatusBadRequest || body.Code != "bad_request" {
		t.Errorf("POST /api/tools with a reader 404 holding ErrUpstream = %d %s, want 400 bad_request", rec.Code, rec.Body.String())
	}
	if _, err := e.Add(t.Context(), &toolbelt.AddRequest{Name: "r", Source: "release:github/o/r"}); !errors.Is(err, toolbelt.ErrUpstream) {
		t.Errorf("errors.Is(Add's error %v, ErrUpstream) = false, want the reader's error reachable", err)
	}
}

// countedError is a reader error that counts how often its As and Unwrap run.
type countedError struct{ calls *atomic.Int32 }

func (countedError) Error() string { return "adapter" }

func (e countedError) Unwrap() error {
	e.calls.Add(1)
	return nil
}

func (e countedError) As(any) bool {
	e.calls.Add(1)
	return false
}

// countedReader is a forgeReader that counts its reads.
type countedReader struct {
	forgeReader
	reads *atomic.Int32
}

func (c countedReader) LatestRelease(ctx context.Context, repo forgeapi.RepoRef) (forgeapi.Release, error) {
	c.reads.Add(1)
	return c.forgeReader.LatestRelease(ctx, repo)
}

func TestAddRoute_TheReaderErrorIsReadOnce(t *testing.T) {
	calls, reads := new(atomic.Int32), new(atomic.Int32)
	dir := t.TempDir()
	e, err := toolbelt.New(&toolbelt.Config{
		ConfigDir: dir,
		ToolsDir:  dir + "/tools",
		Logger:    slog.New(slog.DiscardHandler),
		GitHub:    countedReader{forgeReader{err: countedError{calls}}, reads},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	rec, _ := serve(t, Handler(e, "/api/tools"), http.MethodPost, "/api/tools", `{"name":"r","source":"release:github/o/r"}`)
	if rec.Code != http.StatusBadRequest || reads.Load() == 0 || calls.Load() != 2*reads.Load() {
		t.Errorf("POST /api/tools = %d; the reader's error ran As and Unwrap %d times over %d reads, want once each per read", rec.Code, calls.Load(), reads.Load())
	}
}

// TestAddRoute_AProxySettingErrorHoldingANilIsAnswered pins that a proxy
// setting failure is answered from the engine's verdict, even when the
// app's own error holds a nil *forgeapi.Error.
func TestAddRoute_AProxySettingErrorHoldingANilIsAnswered(t *testing.T) {
	var nilFE *forgeapi.Error
	dir := t.TempDir()
	e, err := toolbelt.New(&toolbelt.Config{
		ConfigDir: dir,
		ToolsDir:  dir + "/tools",
		Logger:    slog.New(slog.DiscardHandler),
		Proxy:     func(*http.Request) (*url.URL, error) { return nil, fmt.Errorf("vault: %w", nilFE) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	rec, _ := serve(t, Handler(e, "/api/tools"), http.MethodPost, "/api/tools", `{"name":"r","source":"release:github/o/r"}`)
	var body httpserver.ErrorResponse
	if jerr := json.Unmarshal(rec.Body.Bytes(), &body); jerr != nil || rec.Code != http.StatusBadRequest || body.Code != "bad_request" ||
		!strings.HasSuffix(body.Message, ": GitHub read: the outbound proxy setting failed") {
		t.Errorf("POST /api/tools with a failing proxy setting = %d %s, want 400 with the fixed proxy text", rec.Code, rec.Body.String())
	}
}
