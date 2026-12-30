package toolbelt

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestLookup_ResolvesAliasesWithoutAnIndex covers the catalog shape a
// consumer builds by hand (an overlay-only or test catalog, whose alias
// index is nil because nothing parsed it): the linear fallback is the only
// thing standing between such a catalog and every aliased name reading as
// unknown.
func TestLookup_ResolvesAliasesWithoutAnIndex(t *testing.T) {
	c := &Catalog{Entries: map[string]CatalogEntry{
		"ripgrep": {Name: "ripgrep", Source: "aqua:BurntSushi/ripgrep", Aliases: []string{"rg"}},
	}}
	cases := []struct {
		query string
		want  string // the entry name, empty for a miss
	}{
		{query: "ripgrep", want: "ripgrep"},
		{query: "rg", want: "ripgrep"},
		{query: "nope", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			got, ok := c.Lookup(tc.query)
			if ok != (tc.want != "") {
				t.Fatalf("Lookup(%q) found = %v, want %v", tc.query, ok, tc.want != "")
			}
			if got.Name != tc.want {
				t.Errorf("Lookup(%q) = %q, want %q", tc.query, got.Name, tc.want)
			}
		})
	}
}

// TestSearch_RanksExactNameOverPrefixOverAlias pins the ranking ladder
// the empty-state UI is ordered by, and the floor under it: a query that
// matches no field of an entry must not return that entry at all. An
// alias that merely EXISTS is not a match, so scoring one as if it were
// puts unrelated tools above the tool the user typed.
func TestSearch_RanksExactNameOverPrefixOverAlias(t *testing.T) {
	c := &Catalog{Entries: map[string]CatalogEntry{
		"widget":    {Name: "widget", Aliases: []string{"wg"}},
		"widgetize": {Name: "widgetize", Aliases: []string{"wz"}},
		"gadget":    {Name: "gadget", Aliases: []string{"widget-compat"}},
		"sprocket":  {Name: "sprocket", Aliases: []string{"sp"}, Description: "turns a widget"},
	}}
	cases := []struct {
		query string
		want  []string
	}{
		// name exact (100), name prefix (80), alias prefix (70),
		// description substring (20).
		{query: "widget", want: []string{"widget", "widgetize", "gadget", "sprocket"}},
		{query: "wz", want: []string{"widgetize"}},
		{query: "unrelated", want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			hits := c.Search(tc.query)
			var got []string
			for i := range hits {
				got = append(got, hits[i].Name)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Search(%q) = %v, want %v", tc.query, got, tc.want)
			}
		})
	}
}

// TestMatch_EveryWordAnywhere pins what a query of several words finds, and
// that a hit counts as its weakest word does.
func TestMatch_EveryWordAnywhere(t *testing.T) {
	const about = "Linter that finds errors in Terraform's modules for the Café"
	for query, want := range map[string]struct {
		kind  MatchKind
		score int
	}{
		"tflint":            {MatchName, 100},
		"TFLint":            {MatchName, 100},
		"tf lint":           {MatchName, 25},
		"terraform lint":    {MatchName, 25},
		"errors linter":     {MatchDescription, 10},
		"terraforms cafe":   {MatchDescription, 10},
		"terraform docker":  {MatchNone, 0},
		`"finds errors" tf`: {MatchDescription, 10},
		`"errors finds"`:    {MatchNone, 0},
		`"finds errors`:     {MatchNone, 0},
		"terraform-lint":    {MatchAlias, 90},
		"\t tflint \n":      {MatchName, 100},
		"'":                 {MatchNone, 0},
		"finds errors":      {MatchDescription, 20},
		"lint lint":         {MatchName, 50},
		"form-l":            {MatchAlias, 20},
		`""`:                {MatchNone, 0},
		"":                  {MatchNone, 0},
	} {
		if kind, score := Match("tflint", []string{"terraform-lint"}, about, query); kind != want.kind || score != want.score {
			t.Errorf("Match(%q) = %s, %d; want %s, %d", query, kind, score, want.kind, want.score)
		}
	}
}

// TestRankEntries_BreaksTiesOnNameLength covers CompareRank's tie-break
// (see its doc comment for the measurement this guards against).
func TestRankEntries_BreaksTiesOnNameLength(t *testing.T) {
	entries := map[string]CatalogEntry{
		"python3":         {Name: "python3"},
		"python-acme-doc": {Name: "python-acme-doc"},
		"python-attrs":    {Name: "python-attrs"},
		"python3-venv":    {Name: "python3-venv"},
	}
	got := rankEntries(entries, "python")
	if len(got) != 4 {
		t.Fatalf("rankEntries(python) returned %d entries, want 4", len(got))
	}
	if got[0].Name != "python3" {
		names := make([]string, 0, len(got))
		for i := range got {
			names = append(names, got[i].Name)
		}
		t.Errorf("rankEntries(python) first = %q, want %q (order: %v)", got[0].Name, "python3", names)
	}
	// An exact match still outranks every prefix match, length regardless.
	entries["py"] = CatalogEntry{Name: "py"}
	if got := rankEntries(entries, "python"); got[0].Name != "python3" {
		t.Errorf("a shorter non-matching name displaced the prefix winner: got %q", got[0].Name)
	}
	if got := rankEntries(entries, "py"); got[0].Name != "py" {
		t.Errorf("rankEntries(py) first = %q, want the exact match %q", got[0].Name, "py")
	}
}

// TestSearchUnavailable_ReportsKnownToolsWithNoInstaller covers the whole
// point of the second map: a tool the catalog knows about and cannot
// install must be findable, so a consumer can say why instead of
// returning nothing. Search must NOT see it, or an older code path would
// offer an install that cannot run.
func TestSearchUnavailable_ReportsKnownToolsWithNoInstaller(t *testing.T) {
	c := &Catalog{
		Entries: map[string]CatalogEntry{
			"pyright": {Name: "pyright", Source: "npm:pyright", Description: "Python LSP"},
		},
		Unavailable: map[string]CatalogEntry{
			"python": {Name: "python", Description: "python language", Reason: "core:python"},
		},
	}
	if got := c.Search("python"); len(got) != 1 || got[0].Name != "pyright" {
		t.Errorf("Search leaked or lost an entry: %+v", got)
	}
	got := c.SearchUnavailable("python")
	if len(got) != 1 || got[0].Name != "python" {
		t.Fatalf("SearchUnavailable(python) = %+v, want the python entry", got)
	}
	if got[0].Reason != "core:python" {
		t.Errorf("SearchUnavailable dropped the reason: got %q", got[0].Reason)
	}
	// An empty query is not a browse surface for uninstallable tools.
	if got := c.SearchUnavailable(""); got != nil {
		t.Errorf("SearchUnavailable(\"\") = %+v, want nil", got)
	}
}

// TestUnavailableIsInvisibleToAnOlderEngine is the compatibility test the
// separate map exists to pass. The published catalog is fetched at runtime
// by engines of any age, so this decodes a document carrying `unavailable`
// into a struct that has no such field, exactly as a predecessor binary
// would, and asserts every reader behaves as it does today. If this test
// ever needs relaxing, the rows have moved somewhere an old engine reads
// and the compatibility argument is void.
func TestUnavailableIsInvisibleToAnOlderEngine(t *testing.T) {
	const doc = `{"entries":{"ripgrep":{"name":"ripgrep","source":"aqua:BurntSushi/ripgrep"}},` +
		`"unavailable":{"python":{"name":"python","reason":"core:python"}}}`

	// The predecessor's view: same package, same parser, no Unavailable.
	type oldEntry struct {
		Name   string `json:"name"`
		Source string `json:"source"`
	}
	var old struct {
		Entries map[string]oldEntry `json:"entries"`
	}
	if err := json.Unmarshal([]byte(doc), &old); err != nil {
		t.Fatalf("an older engine could not parse the catalog at all: %v", err)
	}
	if len(old.Entries) != 1 {
		t.Fatalf("older engine sees %d entries, want 1", len(old.Entries))
	}
	if _, leaked := old.Entries["python"]; leaked {
		t.Fatal("an unavailable entry reached Entries, which is the break this map exists to avoid")
	}

	// The current engine's view: the row is present, and only where it belongs.
	c, err := parseCatalog([]byte(doc))
	if err != nil {
		t.Fatalf("parseCatalog: %v", err)
	}
	if _, ok := c.Lookup("python"); ok {
		t.Error("Lookup resolved an unavailable name; Add would then try to install it")
	}
	if len(c.Featured()) != 0 {
		t.Error("an unavailable entry reached the featured set")
	}
	if errs := VerifyCatalog(c, []string{"python"}); len(errs) != 1 {
		t.Fatalf("VerifyCatalog accepted an unavailable required name: %v", errs)
	} else if !strings.Contains(errs[0].Error(), "core:python") {
		t.Errorf("VerifyCatalog error does not name the reason: %v", errs[0])
	}
}

// TestApplyOverlay_EvictsARevivedNameFromUnavailable covers the delete
// at applyOverlayDoc's revival site (see its comment for why).
func TestApplyOverlay_EvictsARevivedNameFromUnavailable(t *testing.T) {
	c := &Catalog{
		Entries: map[string]CatalogEntry{},
		Unavailable: map[string]CatalogEntry{
			"go":     {Name: "go", Reason: "core:go", Description: "Go language"},
			"python": {Name: "python", Reason: "core:python"},
		},
	}
	ov := []byte(`{"entries":{"go":{"source":"aqua:golang/go","featured":true}}}`)
	if err := ApplyOverlay(c, ov, func(string) (*AquaPackage, error) {
		return &AquaPackage{Type: "github_release"}, nil
	}); err != nil {
		t.Fatalf("ApplyOverlay: %v", err)
	}
	if _, still := c.Unavailable["go"]; still {
		t.Error("an overlay-revived name stayed in Unavailable")
	}
	if e, ok := c.Entries["go"]; !ok || e.Source != "aqua:golang/go" {
		t.Errorf("overlay did not create the installable entry: %+v", e)
	}
	if _, ok := c.Unavailable["python"]; !ok {
		t.Error("eviction removed an unrelated unavailable entry")
	}
}

// TestApplyOverlay_PatchesAnUnavailableDescription covers the display-patch
// path against the other map. An overlay's description is what a consumer
// shows beside the reason, so refusing here would make an overlay's
// currency depend on whether the registry happened to compile that tool.
func TestApplyOverlay_PatchesAnUnavailableDescription(t *testing.T) {
	c := &Catalog{
		Entries:     map[string]CatalogEntry{},
		Unavailable: map[string]CatalogEntry{"python": {Name: "python", Reason: "core:python"}},
	}
	if err := ApplyOverlay(c, []byte(`{"entries":{"python":{"description":"install it in a shell"}}}`), nil); err != nil {
		t.Fatalf("ApplyOverlay: %v", err)
	}
	if got := c.Unavailable["python"].Description; got != "install it in a shell" {
		t.Errorf("description = %q, want the patched text", got)
	}
	if c.Unavailable["python"].Reason != "core:python" {
		t.Error("a display patch overwrote the reason")
	}
	if err := ApplyOverlay(c, []byte(`{"entries":{"nope":{"description":"x"}}}`), nil); err == nil {
		t.Error("a patch against a name in neither map was accepted")
	}
}

// TestMergeOverlayEntry_EveryFieldHasARecordedDecision is the completeness
// guard over a hand-written per-field merge and a struct that grows: a field
// added with no decision reaches neither list and fails here. The merge branch
// itself is asserted in TestApplyOverlay's display-patch subtest; this asserts
// that no field escapes that scrutiny.
func TestMergeOverlayEntry_EveryFieldHasARecordedDecision(t *testing.T) {
	merged := []string{"Description", "Requires", "Probe", "Featured", "Lsp", "LspCommand", "Essential", "Version"}
	// Why a display patch has no business setting each of these.
	notMerged := map[string]string{
		"Name":        "the map key, stamped by overlayReplaceEntry",
		"Source":      "its presence is what selects the replace branch",
		"Reason":      "the compiler's answer about an entry it could not install",
		"Aliases":     "registry data, and Lookup's index is rebuilt from it",
		"Aqua":        "install knowledge",
		"Release":     "install knowledge",
		"Install":     "install knowledge",
		"Uninstall":   "install knowledge",
		"VersionArgs": "install knowledge",
	}

	decided := make(map[string]bool, len(merged)+len(notMerged))
	for _, name := range merged {
		if _, both := notMerged[name]; both {
			t.Errorf("%s is listed as both merged and not merged", name)
		}
		decided[name] = true
	}
	for name := range notMerged {
		decided[name] = true
	}

	entry := reflect.TypeFor[CatalogEntry]()
	fields := make(map[string]bool, entry.NumField())
	for f := range entry.Fields() {
		name := f.Name
		fields[name] = true
		if !decided[name] {
			t.Errorf("CatalogEntry.%s has no merge decision: merge it in mergeOverlayEntry, or list it here with the reason it is not a display patch's business", name)
		}
	}
	for name := range decided {
		if !fields[name] {
			t.Errorf("%s is listed here and is not a field of CatalogEntry", name)
		}
	}
}

func TestVerifyPublished_DoesNotEchoAnInvalidKey(t *testing.T) {
	c := &Catalog{Entries: map[string]CatalogEntry{"bad key\x1b": {Install: "true"}}}
	err := VerifyPublished(c)
	if err == nil || strings.Contains(err.Error(), "bad key") || !strings.Contains(err.Error(), "install") {
		t.Errorf("err = %v, want the field named and the key withheld", err)
	}
}

// TestApplyOverlay_ChangesNothingWhenItFails pins the whole-or-nothing merge:
// an entry that fails after others were merged leaves the catalog as it was.
func TestApplyOverlay_ChangesNothingWhenItFails(t *testing.T) {
	c := &Catalog{
		Entries:     map[string]CatalogEntry{"jq": {Name: "jq", Description: "old", Source: "aqua:jqlang/jq"}},
		Unavailable: map[string]CatalogEntry{"php": {Name: "php", Reason: "core:php"}},
	}
	before := fmt.Sprintf("%+v", *c)
	for name, doc := range map[string]string{
		"an unknown tool":        `{"entries":{"jq":{"description":"new"},"php":{"description":"new"},"nobody":{"description":"x"}}}`,
		"an aqua source without": `{"entries":{"jq":{"description":"new"},"php":{"source":"npm:php"},"z":{"source":"aqua:o/r"}}}`,
	} {
		for range 20 { // map order decides which entry comes first
			if err := ApplyOverlay(c, []byte(doc), nil); err == nil {
				t.Fatalf("%s: ApplyOverlay = nil, want a refusal", name)
			}
			if after := fmt.Sprintf("%+v", *c); after != before {
				t.Fatalf("%s: catalog = %s, want it unchanged: %s", name, after, before)
			}
		}
	}
}

// TestApplyOverlay_RefusesWhatItDoesNotKnow pins that a hand edit's misspelled
// word is an error with its place, and that a comment is none.
func TestApplyOverlay_RefusesWhatItDoesNotKnow(t *testing.T) {
	for name, tc := range map[string]struct{ doc, want string }{
		"a misspelled word":       {`{"entries":{"jq":{"essentials":true}}}`, "a word the overlay format does not know, at byte 18"},
		"a misspelled top word":   {`{"entires":{"jq":{}}}`, ""},
		"null":                    {`null`, "no entries object"},
		"no entries":              {`{"_comment":"x"}`, "no entries object"},
		"entries null":            {`{"entries":null}`, "no entries object"},
		"comments, top and entry": {`{"_comment":["a","b"],"entries":{"jq":{"_comment":"why","essential":true}}}`, "-"},
		"a hint for Renovate":     {`{"entries":{"jq":{"upstream":{"datasource":"npm"},"essential":true}}}`, "-"},
		"nothing in it":           {`{"entries":{}}`, "-"},
	} {
		c := &Catalog{Entries: map[string]CatalogEntry{"jq": {Name: "jq", Source: "aqua:jqlang/jq"}}}
		err := ApplyOverlay(c, []byte(tc.doc), nil)
		switch {
		case tc.want == "-" && err != nil:
			t.Errorf("%s: ApplyOverlay = %v, want nil", name, err)
		case tc.want != "-" && (err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "jq")):
			t.Errorf("%s: ApplyOverlay = %v, want a refusal with %q and no name of a tool", name, err, tc.want)
		}
	}
}

// TestCatalogOverlays_EachFileCountsAlone pins that a broken file costs only
// itself, at a start with and without a refresh cache.
func TestCatalogOverlays_EachFileCountsAlone(t *testing.T) {
	dir := t.TempDir()
	write := func(name, doc string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	logs := &logCapture{}
	e, err := New(&Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(logs),
		CatalogOverlays: []string{
			write("first.json", `{"entries":{"one":{"source":"npm:one","essential":true}}}`),
			write("broken.json", `{"entries":{"two":{"source":"npm:two","essentials":true}}}`),
			write("hidden.json", `{"entries":{"four":{"source":"npm:four"},"absent":{"requires":["../x"]}}}`),
			filepath.Join(dir, "missing.json"),
			write("last.json", `{"entries":{"three":{"source":"npm:three"}}}`),
		},
	})
	if err != nil {
		t.Fatalf("New = %v, want it started", err)
	}
	shutdownForTest(t, e)
	for name, want := range map[string]bool{"one": true, "two": false, "three": true, "four": false} {
		if got, ok := e.cat().Lookup(name); ok != want || got.Essential != (name == "one") {
			t.Errorf("%s = %+v, %v; want present: %v", name, got, ok, want)
		}
	}
	for _, file := range []string{"broken.json", "hidden.json", "missing.json"} {
		if !logs.has("ERROR", "a catalog overlay was left out", "overlay="+file) {
			t.Errorf("logs = %q, want a line on %s", logs.all(), file)
		}
	}
}

// TestApplyOverlay_TakesWhatAFileMayHold pins one limit for reading and
// decoding an overlay file.
func TestApplyOverlay_TakesWhatAFileMayHold(t *testing.T) {
	c := &Catalog{Entries: map[string]CatalogEntry{"jq": {Name: "jq", Source: "aqua:jqlang/jq"}}}
	doc := `{"entries":{"jq":{"description":"` + strings.Repeat("x", 9<<20) + `"}}}`
	if err := ApplyOverlay(c, []byte(doc), nil); err != nil {
		t.Errorf("ApplyOverlay of 9 MiB = %v, want it applied", err)
	}
}
