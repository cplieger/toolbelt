package toolbelt

import (
	"maps"
	"reflect"
	"slices"
	"testing"
)

// An overlay leaves a catalog the engine would load, or leaves it as it was.
func FuzzApplyOverlay(f *testing.F) {
	for _, seed := range []string{
		`{"entries":{"gh":{"essential":true,"version":"v2.0.0"}}}`,
		`{"entries":{"gopls":{"lsp":true,"lsp_command":["gopls"],"description":"held"}}}`,
		`{"entries":{"new":{"source":"npm:new","requires":["gh"],"aliases":["n"]}}}`,
		`{"entries":{"old":{"source":"manual","install":"true","probe":"old"}}}`,
		`{"_comment":["x"],"entries":{"gh":{"upstream":{"a":1}}}}`,
		`{"entries":{"gh":{"requires":["../x"]}}}`,
		`{"entries":{"../x":{"source":"npm:x"}}}`,
		`{"entries":{"gh":{"lsp_command":["/bin/sh","-c","x"]}}}`,
		`{"entries":{"x":{"source":"aqua:o/r"}}}`,
		`{"entries":{"gh":{"sorce":"npm:x"}}}`,
		`{"entries":null}`, `{`, ``,
	} {
		f.Add([]byte(seed))
	}
	base := func() *Catalog {
		return &Catalog{
			Entries: map[string]CatalogEntry{
				"gh":    {Name: "gh", Source: "aqua:cli/cli", Description: "GitHub"},
				"gopls": {Name: "gopls", Source: "go:golang.org/x/tools/gopls", Aliases: []string{"go-ls"}},
			},
			Unavailable: map[string]CatalogEntry{"old": {Name: "old", Reason: "no build"}},
		}
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		c := base()
		if err := ApplyOverlay(c, data, nil); err != nil {
			if want := base(); !reflect.DeepEqual(c.Entries, want.Entries) || !reflect.DeepEqual(c.Unavailable, want.Unavailable) {
				t.Fatalf("ApplyOverlay(%q) = %v and changed the catalog", data, err)
			}
			return
		}
		if errs := VerifyCatalog(c, nil); len(errs) != 0 {
			t.Fatalf("ApplyOverlay(%q) left a catalog the engine refuses: %v", data, errs)
		}
		for _, name := range slices.Sorted(maps.Keys(base().Entries)) {
			if _, ok := c.Entries[name]; !ok {
				t.Fatalf("ApplyOverlay(%q) removed %s", data, name)
			}
		}
	})
}
