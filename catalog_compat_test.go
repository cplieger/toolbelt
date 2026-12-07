package toolbelt

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

// TestPublishedCatalogShapeDecodes pins that a catalog in the published
// shape (testdata trimmed from tool-catalog.json, refs as tag strings) loads
// with and without commits, so a released file stays readable.
func TestPublishedCatalogShapeDecodes(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "tool-catalog-published.json"))
	if err != nil {
		t.Fatal(err)
	}
	wantRefs := map[string]string{"aqua": "v4.596.0", "mise": "v2026.12.4"}
	t.Run("refs only", func(t *testing.T) {
		c, err := parseCatalog(data)
		if err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(c.Refs, wantRefs) || c.Commits != nil {
			t.Errorf("refs = %v, commits = %v, want %v and none", c.Refs, c.Commits, wantRefs)
		}
		if _, ok := c.Lookup("rg"); !ok {
			t.Error("want the ripgrep entry loaded")
		}
		if errs := VerifyCatalog(c, []string{"jq"}); len(errs) > 0 {
			t.Errorf("VerifyCatalog = %v", errs)
		}
	})
	t.Run("with commits", func(t *testing.T) {
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		wantCommits := map[string]string{"aqua": "0123abcd", "mise": "fedcba9876543210"}
		doc["commits"] = wantCommits
		withCommits, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		c, err := parseCatalog(withCommits)
		if err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(c.Refs, wantRefs) || !maps.Equal(c.Commits, wantCommits) {
			t.Errorf("refs = %v, commits = %v, want %v, %v", c.Refs, c.Commits, wantRefs, wantCommits)
		}
	})
}

// TestNewCatalogDecodesForAnOlderEngine pins that a catalog this release
// writes still decodes into the Refs type every released engine reads.
func TestNewCatalogDecodesForAnOlderEngine(t *testing.T) {
	data, err := json.Marshal(&Catalog{
		Refs:    map[string]string{"mise": "v2026.12.4"},
		Commits: map[string]string{"mise": "c0ffee"},
		Entries: map[string]CatalogEntry{"jq": {Name: "jq", Source: "aqua:jqlang/jq"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var older struct {
		Refs    map[string]string       `json:"refs,omitempty"`
		Entries map[string]CatalogEntry `json:"entries"`
	}
	if err := json.Unmarshal(data, &older); err != nil {
		t.Fatalf("an older engine cannot decode %s: %v", data, err)
	}
	if older.Refs["mise"] != "v2026.12.4" || len(older.Entries) != 1 {
		t.Errorf("older view = %+v, want the tag and the entry", older)
	}
}
