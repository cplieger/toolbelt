package httpapi

import (
	"encoding/json"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/errcode"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpserver/v3/httpservertest"
	"github.com/cplieger/toolbelt/v3"
)

// httpserverWritten are the httpserver codes this package answers.
var httpserverWritten = []errcode.Code{"bad_request", "cross_origin_refused", "internal_error", "method_not_allowed", "not_found"}

// The source writes exactly the codes CodeSpecs and httpserver's own CodeSpecs
// list, and CodeSpecs claims none of httpserver's, so a catalog's AddOwned
// takes both without a clash.
func TestCodeSpecs_matchSource(t *testing.T) {
	own := CodeSpecs()
	all := httpserver.CodeSpecs()
	for code := range own {
		if _, clash := all[code]; clash {
			t.Errorf("CodeSpecs lists %q, which httpserver owns", code)
		}
	}
	maps.Copy(all, own)
	written := maps.Clone(all)
	for code := range httpserver.CodeSpecs() {
		if !slices.Contains(httpserverWritten, code) {
			delete(written, code)
		}
	}
	httpservertest.CheckCodeSpecs(t, ".", written)
}

// Every code the route table names answers the status its spec holds, so a
// host binding Routes itself documents the same status Handler writes.
func TestRoutesCodes_matchSpecs(t *testing.T) {
	all := httpserver.CodeSpecs()
	maps.Copy(all, CodeSpecs())
	for _, rt := range Routes() {
		for _, c := range rt.Codes {
			spec, ok := all[errcode.Code(c.Code)]
			if !ok || spec.Status != c.Status || spec.Remediation == "" {
				t.Errorf("%s %s: code %q status %d has no matching spec with a remediation (%+v)", rt.Method, rt.Suffix, c.Code, c.Status, spec)
			}
		}
	}
}

// Every code this package owns carries the tool_ prefix, so a catalog that
// merges several libraries' codes takes them without a clash; the forge rate
// limit code is shared with the Job wire and keeps its name.
func TestCodeSpecs_OwnedCodesArePrefixed(t *testing.T) {
	for code := range CodeSpecs() {
		if code != toolbelt.ErrorCodeForgeRateLimited && !strings.HasPrefix(string(code), "tool_") {
			t.Errorf("code %q lacks the tool_ prefix", code)
		}
	}
}

// Without WithErrors a refusal of this package's own code carries its
// remediation; with it, every plain refusal goes through the given writer, and
// the refusals with extra fields keep their remediation either way.
func TestRefusalsCarryRemediation(t *testing.T) {
	const doc = `{"entries":{"gh":{"name":"gh","source":"manual","version":"1","install":"true","essential":true}}}`
	e, h := newHandlerWithCatalog(t, doc)
	if _, err := e.Add(t.Context(), &toolbelt.AddRequest{Name: "gh", Disabled: true}); err != nil {
		t.Fatalf("Setup: add gh: %v", err)
	}
	rec, _ := serve(t, h, http.MethodPost, "/api/tools/gh/install", "")
	var body httpserver.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Code != "tool_disabled" || body.Remediation != codeSpecs["tool_disabled"].Remediation {
		t.Errorf("default writer answered %s, want tool_disabled with its remediation", rec.Body.String())
	}

	var got []errcode.Code
	custom := Handler(e, "/api/tools", WithErrors(func(w http.ResponseWriter, r *http.Request, status int, code errcode.Code, msg string) {
		got = append(got, code)
		httpserver.WriteError(w, r, status, code, msg)
	}))
	serve(t, custom, http.MethodPost, "/api/tools/gh/install", "")
	rec, _ = serve(t, custom, http.MethodDelete, "/api/tools/gh", "")
	if len(got) != 1 || got[0] != "tool_disabled" {
		t.Errorf("WithErrors writer saw %v, want [tool_disabled]", got)
	}
	var ess EssentialResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &ess); err != nil || rec.Code != http.StatusConflict || ess.Code != "tool_essential" ||
		ess.Tool != "gh" || ess.Remediation != codeSpecs["tool_essential"].Remediation {
		t.Errorf("DELETE essential under WithErrors = %d %s, want 409 tool_essential naming gh with its remediation", rec.Code, rec.Body.String())
	}

	env := newErrorResponse(nil, "tool_has_dependents", "tool has dependents: x")
	if env.Remediation != codeSpecs["tool_has_dependents"].Remediation || env.RequestID == "" {
		t.Errorf("has_dependents envelope = %+v, want its remediation and a request id", env)
	}
}

// TestSetRetryAfterRoundsUpAndNeverWraps pins the header's whole seconds,
// rounded up and at least one, up to the longest wait a time.Duration holds.
func TestSetRetryAfterRoundsUpAndNeverWraps(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                       "1",
		time.Nanosecond:         "1",
		time.Second:             "1",
		1500 * time.Millisecond: "2",
		math.MaxInt64:           "9223372037",
	} {
		rec := httptest.NewRecorder()
		setRetryAfter(rec, d)
		if got := rec.Header().Get("Retry-After"); got != want {
			t.Errorf("setRetryAfter(%v) = %q, want %q", d, got, want)
		}
	}
}
