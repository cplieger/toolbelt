package httpapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/toolbelt/v3"
)

// TestDisplayProjectionsCleanControlAndBidi pins that the catalog refs and
// generated stamp, search descriptions and reasons, and inventory
// descriptions leave the API cleaned, keeping their printable text.
func TestDisplayProjectionsCleanControlAndBidi(t *testing.T) {
	const bidi = "\u202e"
	dir := t.TempDir()
	cat := `{"refs":{"mise` + bidi + `":"REFMARK\u001b[31m","a b":"one","a\nb":"two"},` +
		`"commits":{"mise` + bidi + `":"c0ffee","a b":"beef","a\nb":"f00d"},` +
		`"generated":"2026-01-01T00:00:00Z` + bidi + `",` +
		`"entries":{"widget":{"name":"widget","source":"npm:widget","description":"DESCMARK` + bidi + `\u0085"}},` +
		`"unavailable":{"gadget":{"name":"gadget","reason":"REASONMARK\u001b]0;t\u0007"}}}`
	catPath := filepath.Join(dir, "catalog.json")
	if err := os.WriteFile(catPath, []byte(cat), 0o600); err != nil {
		t.Fatal(err)
	}
	e, err := toolbelt.New(&toolbelt.Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(slog.DiscardHandler),
		CatalogPath: catPath,
		Seed: &toolbelt.Manifest{Tools: map[string]toolbelt.Tool{
			"hand": {Source: "npm:hand", Description: "INVMARK" + bidi + "\x1b[2J"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	h := Handler(e, "/api/tools")
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	get := func(t *testing.T, path string) string {
		t.Helper()
		res, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}

	routes := map[string]struct{ path, keep string }{
		"catalog refs":        {"/api/tools/catalog", "REFMARK"},
		"search description":  {"/api/tools/search?q=widget", "DESCMARK"},
		"search reason":       {"/api/tools/search?q=gadget&unavailable", "REASONMARK"},
		"inventory describes": {"/api/tools", "INVMARK"},
	}
	for name, r := range routes {
		t.Run(name, func(t *testing.T) {
			body := get(t, r.path)
			var decoded any
			if err := json.Unmarshal([]byte(body), &decoded); err != nil {
				t.Fatalf("decode %s: %v", body, err)
			}
			for _, s := range jsonStrings(decoded) {
				if strings.ContainsFunc(s, textsafe.IsUnsafeSingleLine) {
					t.Errorf("%s serves %q, which carries a control or bidi rune", r.path, s)
				}
			}
			if !strings.Contains(body, r.keep) {
				t.Errorf("%s = %s, want the printable text %q kept", r.path, body, r.keep)
			}
		})
	}
	t.Run("catalog generated and colliding refs", func(t *testing.T) {
		var info toolbelt.CatalogInfo
		if err := json.Unmarshal([]byte(get(t, "/api/tools/catalog")), &info); err != nil {
			t.Fatal(err)
		}
		if info.Generated != "" {
			t.Errorf("generated = %q, want an unparseable stamp omitted", info.Generated)
		}
		if _, ok := info.Refs["a b"]; ok || len(info.Refs) != 1 {
			t.Errorf("refs = %q, want the two keys that clean to %q both left out", info.Refs, "a b")
		}
		wantKey := textsafe.SanitizeSingleLine("mise" + bidi)
		if !maps.Equal(info.Commits, map[string]string{wantKey: "c0ffee"}) {
			t.Errorf("commits = %q, want only the kept ref's commit under its cleaned key %q", info.Commits, wantKey)
		}
	})
}

// jsonStrings returns every key and string value in a decoded JSON value.
func jsonStrings(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, x := range v {
			out = append(out, jsonStrings(x)...)
		}
		return out
	case map[string]any:
		var out []string
		for k, x := range v {
			out = append(out, k)
			out = append(out, jsonStrings(x)...)
		}
		return out
	default:
		return nil
	}
}
