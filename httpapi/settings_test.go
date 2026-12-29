package httpapi

import (
	"net/http"
	"testing"

	"github.com/cplieger/toolbelt/v3"
)

// TestSettingsRoutes pins the round trip, that a body without the field or with
// a value out of range changes nothing, and that a tool may be called settings.
func TestSettingsRoutes(t *testing.T) {
	srv := newServer(t)
	read := func() toolbelt.Count {
		t.Helper()
		var got toolbelt.Settings
		if code := call(t, srv, http.MethodGet, "/api/tools/settings", "", &got); code != http.StatusOK {
			t.Fatalf("GET = %d, want 200", code)
		}
		return got.MinReleaseAgeDays
	}
	if days := read(); days != 0 {
		t.Errorf("a new list waits %d days, want 0", days)
	}
	var answered toolbelt.Settings
	if code := call(t, srv, http.MethodPut, "/api/tools/settings", `{"min_release_age_days":3}`, &answered); code != http.StatusOK || answered.MinReleaseAgeDays != 3 {
		t.Errorf("PUT = %d %+v, want 200 with 3 days", code, answered)
	}
	for _, body := range []string{`{}`, `{"min_release_age_days":-1}`, `{"min_release_age_days":366}`, `{"min_release_age_days":1,"x":1}`} {
		if code := call(t, srv, http.MethodPut, "/api/tools/settings", body, nil); code != http.StatusBadRequest {
			t.Errorf("PUT %s = %d, want 400", body, code)
		}
	}
	if days := read(); days != 3 {
		t.Errorf("after refused writes the list waits %d days, want 3", days)
	}
	if code := call(t, srv, http.MethodPost, "/api/tools", `{"name":"settings","source":"manual","version":"1","disabled":true}`, nil); code != http.StatusAccepted {
		t.Fatalf("add a tool named settings = %d, want 202", code)
	}
	if code := call(t, srv, http.MethodPatch, "/api/tools/settings", `{"description":"x"}`, nil); code != http.StatusAccepted {
		t.Errorf("PATCH the tool named settings = %d, want 202", code)
	}
}
