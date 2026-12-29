package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/cplieger/go/core/errcode"
	"github.com/cplieger/toolbelt/v3"
)

// writeFrom sends a write of rt to h as a page would, with the given headers,
// and returns its status and error code.
func writeFrom(t *testing.T, h http.Handler, method, path string, headers map[string]string) (status int, code string) {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, "http://tools.example"+path, strings.NewReader(`{"no_such_member":1}`))
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	var env struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	return rec.Code, env.Code
}

// asHost binds every route itself, as a host that calls Routes does.
func asHost(e *toolbelt.Engine, opts ...Option) http.Handler {
	mux := http.NewServeMux()
	for _, rt := range Routes(opts...) {
		mux.Handle(rt.Method+" /api/tools"+rt.Suffix, rt.Handler(e))
	}
	return mux
}

func TestWrites_RefuseAnotherSitesPage(t *testing.T) {
	e, _ := newHandler(t)
	for name, h := range map[string]http.Handler{"Handler": Handler(e, "/api/tools"), "Routes": asHost(e)} {
		for _, rt := range routes {
			path := routePath(t, "/api/tools", rt.suffix)
			for from, headers := range map[string]map[string]string{
				"another site":            {"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"},
				"a sibling domain":        {"Sec-Fetch-Site": "same-site", "Origin": "https://other.example"},
				"another site, old style": {"Origin": "http://evil.example"},
				"no site it will name":    {"Origin": "null"},
			} {
				status, code := writeFrom(t, h, rt.method, path, headers)
				if rt.method == http.MethodGet {
					if status != http.StatusOK {
						t.Errorf("%s: GET %s from %s = %d %s, want it answered", name, path, from, status, code)
					}
				} else if status != http.StatusForbidden || code != "cross_origin_refused" {
					t.Errorf("%s: %s %s from %s = %d %s, want it refused", name, rt.method, path, from, status, code)
				}
			}
		}
	}
	if active, _, recent := e.Jobs(); active != nil || len(recent) != 0 {
		t.Errorf("jobs after refused writes = %v, %v, want none", active, recent)
	}
}

func TestWrites_AdmitTheOwnPageAndPrograms(t *testing.T) {
	e, _ := newHandler(t)
	h := Handler(e, "/api/tools")
	for from, headers := range map[string]map[string]string{
		"the own page":             {"Sec-Fetch-Site": "same-origin", "Origin": "https://tools.example"},
		"the own page, old style":  {"Origin": "http://tools.example"},
		"a program":                nil,
		"the address bar, no site": {"Sec-Fetch-Site": "none"},
	} {
		if status, code := writeFrom(t, h, http.MethodPost, "/api/tools", headers); status != http.StatusBadRequest || code != "bad_request" {
			t.Errorf("POST from %s = %d %s, want it to reach the route's own 400", from, status, code)
		}
	}
}

func TestWithOwnOriginCheck_LeavesTheCheckToTheApp(t *testing.T) {
	e, _ := newHandler(t)
	headers := map[string]string{"Origin": "http://nas.example"}
	for name, h := range map[string]http.Handler{
		"Handler": Handler(e, "/api/tools", WithOwnOriginCheck()), "Routes": asHost(e, WithOwnOriginCheck()),
	} {
		if status, code := writeFrom(t, h, http.MethodPost, "/api/tools", headers); status != http.StatusBadRequest || code != "bad_request" {
			t.Errorf("%s: POST = %d %s, want it to reach the route's own 400", name, status, code)
		}
	}
}

func TestRoutes_ListTheOriginRefusalWhereItCanHappen(t *testing.T) {
	for _, own := range []bool{false, true} {
		var opts []Option
		if own {
			opts = append(opts, WithOwnOriginCheck())
		}
		for _, rt := range Routes(opts...) {
			listed := slices.ContainsFunc(rt.Codes, func(c Code) bool { return c.Code == "cross_origin_refused" })
			if want := rt.Method != http.MethodGet && !own; listed != want {
				t.Errorf("%s with an own check %v lists the refusal = %v, want %v", rt.Name, own, listed, want)
			}
		}
	}
}

func TestOriginRefusal_GoesThroughTheAppsWriter(t *testing.T) {
	e, _ := newHandler(t)
	var wrote errcode.Code
	h := Handler(e, "/api/tools", WithErrors(func(w http.ResponseWriter, _ *http.Request, status int, code errcode.Code, _ string) {
		wrote = code
		w.WriteHeader(status)
	}))
	if status, _ := writeFrom(t, h, http.MethodPost, "/api/tools/update", map[string]string{"Sec-Fetch-Site": "cross-site"}); status != http.StatusForbidden || wrote != "cross_origin_refused" {
		t.Errorf("status = %d, the app's writer got %q, want 403 and cross_origin_refused", status, wrote)
	}
}
