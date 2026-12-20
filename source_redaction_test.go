package toolbelt

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// assertNoMarker fails when any surface carries marker.
func assertNoMarker(t *testing.T, marker string, surfaces map[string]string) {
	t.Helper()
	for where, text := range surfaces {
		if strings.Contains(text, marker) {
			t.Errorf("%s carries %s:\n%s", where, marker, text)
		}
	}
}

// TestRefusedSourceIsNeverEchoed pins that a source failing its structure
// check is refused wherever a row becomes installable, before anything
// prints it, and that the refusal names only the source kind.
func TestRefusedSourceIsNeverEchoed(t *testing.T) {
	const marker = "sourceMarker"
	t.Run("add", func(t *testing.T) {
		for _, src := range []string{"npm:" + marker + " x", "pip:-" + marker, "cargo:9" + marker, "go:" + marker + "/x", "release:github/o/" + marker + " x"} {
			for _, disabled := range []bool{false, true} {
				e := newTestEngineClient(t, nil, offlineClient(), nil)
				_, err := e.Add(t.Context(), &AddRequest{Name: "tool", Source: src, Version: "1.0.0", Disabled: disabled})
				if err == nil {
					t.Fatalf("Add(%q, disabled=%v) accepted", src, disabled)
				}
				assertNoMarker(t, marker, map[string]string{"add error": err.Error()})
			}
		}
	})
	t.Run("hydration", func(t *testing.T) {
		cat := &Catalog{Entries: map[string]CatalogEntry{"tool": {Name: "tool", Source: "npm:" + marker + " x"}}}
		e := newTestEngineClient(t, cat, offlineClient(), nil)
		logs := captureLogs(e)
		if err := e.store.MutateManifest(func(m *Manifest) error {
			m.Tools["tool"] = Tool{}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		job, err := e.Install("tool")
		if err != nil {
			t.Fatal(err)
		}
		final := waitJob(t, e, job.ID)
		deliverEveryView(e)
		m, _ := e.store.LoadManifest()
		if got := m.Tools["tool"].Source; got != "" {
			t.Errorf("hydrated source = %q, want the row left sparse", got)
		}
		if final.State != JobFailed || !strings.Contains(final.Error, "catalog's source for this entry is invalid") {
			t.Errorf("job = %+v, want the invalid catalog source named", final)
		}
		assertNoMarker(t, marker, map[string]string{
			"job error":  final.Error,
			"job output": strings.Join(final.OutputTail, "\n"),
			"logger":     strings.Join(logs.all(), "\n"),
		})
	})
}

// TestSourceGrammarsAcceptCatalogRefs pins that each package-manager grammar
// accepts the shapes the published catalog uses and refuses option-like or
// URL-like refs.
func TestSourceGrammarsAcceptCatalogRefs(t *testing.T) {
	valid := []string{
		"npm:typescript", "npm:@qwen-code/qwen-code", "npm:@owloops/claude-powerline",
		"pip:git-filter-repo", "pip:ruamel.yaml", "pip:code_review_graph",
		"cargo:tokei", "cargo:magika-cli",
		"go:github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen", "go:connectrpc.com/connect/v2/cmd/protoc-gen-connect-go",
		"aqua:cli/cli", "aqua:kubernetes/kubectl/sub", "release:gitlab/o.x/r_y",
	}
	for _, src := range valid {
		if err := validateSource(src, ""); err != nil {
			t.Errorf("validateSource(%q) = %v, want nil", src, err)
		}
	}
	invalid := []string{
		"npm:-g", "npm:@/x", "npm:@s/", "npm:a b", "npm:a@1",
		"pip:-r", "pip:a==1", "pip:a.", "cargo:-x", "cargo:1x", "cargo:a.b",
		"go:-x", "go:example/x", "go:github.com/a@v1", "go:https://h/x",
		"aqua:noslash", "aqua:o/-r", "aqua:o/../r", "release:github/o/r?x",
	}
	for _, src := range invalid {
		if err := validateSource(src, ""); err == nil {
			t.Errorf("validateSource(%q) = nil, want a refusal", src)
		}
	}
}

// TestRegistryErrorsOmitTheURL pins that a registry failure names the host,
// never the path or query, while errors.As and isNotFound still reach the
// status.
func TestRegistryErrorsOmitTheURL(t *testing.T) {
	const marker = "registryMarker"
	const overflow = "98765432109876543210987654321"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "missing"):
			http.NotFound(w, r)
		case strings.Contains(r.URL.Path, "broken"):
			w.WriteHeader(http.StatusInternalServerError)
		default:
			_, _ = w.Write([]byte(`{"x":` + overflow + `}`))
		}
	}))
	defer srv.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	v := newTestVersionResolver(http.DefaultClient)

	t.Run("not found", func(t *testing.T) {
		err := v.getJSON(t.Context(), labelRegistry, weburl.New(srv.URL+"/missing/"+marker+"?q="+marker), &struct{}{})
		if !isNotFound(err) {
			t.Errorf("getJSON(404) = %v, want isNotFound", err)
		}
		assertNoMarker(t, marker, map[string]string{"error": err.Error()})
	})
	t.Run("server error", func(t *testing.T) {
		err := v.getJSON(t.Context(), labelRegistry, weburl.New(srv.URL+"/broken/"+marker+"?q="+marker), &struct{}{})
		se, ok := errors.AsType[*httpclient.StatusError](err)
		if !ok || se.Code != http.StatusInternalServerError || !strings.Contains(err.Error(), "HTTP 500") {
			t.Errorf("getJSON(500) = %v, want HTTP 500 reachable through errors.As", err)
		}
		assertNoMarker(t, marker, map[string]string{"error": err.Error()})
	})
	t.Run("transport", func(t *testing.T) {
		err := v.getJSON(t.Context(), labelRegistry, weburl.New(closedURL+"/"+marker+"?q="+marker), &struct{}{})
		if err == nil {
			t.Fatal("getJSON(closed server) succeeded")
		}
		assertNoMarker(t, marker, map[string]string{"error": err.Error()})
	})
	t.Run("decode", func(t *testing.T) {
		err := v.getJSON(t.Context(), labelRegistry, weburl.New(srv.URL+"/ok"), &struct{ X int }{})
		if err == nil {
			t.Fatal("getJSON(overflowing body) succeeded")
		}
		assertNoMarker(t, overflow, map[string]string{"error": err.Error()})
	})
}

// TestInvalidRequiresIsRefusedByIndex pins that a dependency name failing
// the tool-name grammar is refused before planning, naming its index only.
func TestInvalidRequiresIsRefusedByIndex(t *testing.T) {
	const marker = "requiresMarker"
	bad := []string{"fine", "private " + marker}
	t.Run("add", func(t *testing.T) {
		e := newTestEngineClient(t, nil, offlineClient(), nil)
		_, err := e.Add(t.Context(), &AddRequest{Name: "tool", Source: "npm:fine-tool", Requires: bad})
		if err == nil || !strings.Contains(err.Error(), "requires[1]") {
			t.Fatalf("Add = %v, want requires[1] refused", err)
		}
		assertNoMarker(t, marker, map[string]string{"add error": err.Error()})
		if m, _ := e.store.LoadManifest(); len(m.Tools) != 0 {
			t.Errorf("the refused add was recorded: %v", m.Tools)
		}
	})
	t.Run("patch", func(t *testing.T) {
		e := newTestEngineClient(t, nil, offlineClient(), nil)
		if err := e.store.MutateManifest(func(m *Manifest) error {
			m.Tools["tool"] = manualEntry("tool")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		_, err := e.Patch("tool", PatchRequest{Requires: &bad})
		if err == nil || !strings.Contains(err.Error(), "requires[1]") {
			t.Fatalf("Patch = %v, want requires[1] refused", err)
		}
		assertNoMarker(t, marker, map[string]string{"patch error": err.Error()})
	})
	t.Run("hand-edited manifest", func(t *testing.T) {
		m := &Manifest{Tools: map[string]Tool{"tool": {Source: SourceManual, Install: "true", Requires: bad}}}
		err := validateManifest(m)
		if err == nil {
			t.Fatal("validateManifest accepted an invalid requires entry")
		}
		assertNoMarker(t, marker, map[string]string{"manifest error": err.Error()})
	})
}
