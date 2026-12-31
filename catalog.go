package toolbelt

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/jsonx"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/go/textfold"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// fieldLspCommand names CatalogEntry.LspCommand in a refusal.
const fieldLspCommand = "lsp_command"

// CatalogEntry is one tool in the compiled catalog: the mise-registry
// name/description joined with the preferred install source and, for aqua
// sources, the embedded aqua package definition. Overlay entries (curated) may
// add requires/manual install commands and the lsp marker.
// Its slice fields (Aliases, Requires, VersionArgs) and its Aqua pointer alias
// the shared catalog, which is never edited in place: writing through them
// corrupts it for every other caller, so copy what you intend to change.
type CatalogEntry struct {
	Aqua *AquaPackage `json:"aqua,omitempty"`
	// Release carries the registry's install hints for a release-backed
	// entry (see ReleaseHints). Absent for every other source.
	Release *ReleaseHints `json:"release,omitempty"`
	// Reason is set only on Catalog.Unavailable entries: the registry
	// backend the compiler could not use, e.g. "core:python" or
	// "vfox:mise-plugins/vfox-postgres". It is the whole explanation a
	// consumer can show for a tool it knows about and cannot install.
	Reason      string `json:"reason,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Source      string `json:"source"`
	// Version is what an install without a version takes. On any source but
	// manual and apt it also holds the tool: every update goes to it, an older
	// one included, for a tool whose newest release another one cannot work
	// with. A row the user pinned moves only when it is updated by its name.
	Version   string   `json:"version,omitempty"`
	Install   string   `json:"install,omitempty"`   // manual-source entries
	Uninstall string   `json:"uninstall,omitempty"` // manual-source entries
	Probe     string   `json:"probe,omitempty"`     // manual-source entries
	Aliases   []string `json:"aliases,omitempty"`
	// VersionArgs declares the tool's version-reporting shape, e.g.
	// ["--version"] or ["version"]. Hydrated onto manifest entries, it
	// upgrades the install probe from "the binary runs" to "the binary
	// reports the recorded version" (see Tool.VersionArgs).
	VersionArgs []string `json:"version_args,omitempty"`
	Requires    []string `json:"requires,omitempty"`
	Featured    bool     `json:"featured,omitempty"`
	// Lsp marks language-server entries; drives the consumers'
	// no-LSP-enabled warning and UI badges.
	Lsp bool `json:"lsp,omitempty"`
	// LspCommand starts the entry's language server: the name of one of its
	// commands in bin/ and its arguments. The engine then asks the server to
	// initialize after an install and names one that cannot serve
	// (ToolInfo.ServerError). Only an app's own files set it.
	LspCommand []string `json:"lsp_command,omitempty"`
	// Essential marks a tool the PRODUCT depends on: removing it breaks a
	// feature the user did not ask to lose, so the engine refuses (
	// ErrEssential). Declared by a consumer's BUNDLED TOOLS file, never
	// by registry data: "this app needs X" is a fact about the app, not
	// about X. Not a lock on version or install state: an essential tool can
	// still be updated or DISABLED, only deletion is refused. Companion
	// to Featured: Essential is NECESSARY, Featured is RECOMMENDED.
	Essential bool `json:"essential,omitempty"`
}

// Catalog is the compiled tool-catalog.json document.
type Catalog struct {
	// Refs records the upstream registry tags this catalog was
	// compiled from, keyed by registry name (informational).
	Refs map[string]string `json:"refs,omitempty"`
	// Commits records the commit each Refs tag named, keyed by the same
	// registry names; it tells a moved tag apart. Its own field because
	// engines before v3.16.0-dev.35 decode Refs as a string map.
	Commits map[string]string `json:"commits,omitempty"`
	// Licenses carries the upstream registries' license texts, keyed by
	// registry name (mise, aqua-registry). The compiled catalog embeds
	// data derived from both (MIT), and MIT requires the copyright +
	// permission notice to travel with copies — embedding the texts
	// makes every copy (baked, cached, fetched) self-contained.
	Licenses map[string]string       `json:"licenses,omitempty"`
	Entries  map[string]CatalogEntry `json:"entries"`
	// Unavailable holds registry entries with no install source at all,
	// each carrying a Reason, under names Entries does not hold.
	// It is a separate map because an older engine ignores an unknown
	// top-level key but would offer a sourceless row in Entries and then fail
	// its Add. Membership does not depend on architecture.
	Unavailable map[string]CatalogEntry `json:"unavailable,omitempty"`
	// Backends names the tool each source kind needs installed first:
	// npm needs node, pip needs uv (see backendFor). DATA rather than an
	// engine map, because which catalog entry provides npm is a fact
	// about the catalog, not the mechanism — a consumer bundling a
	// different provider says so here. Absent/partial falls back to
	// defaultBackends, so an older compiled catalog keeps working.
	Backends map[string]string `json:"backends,omitempty"`
	// aliases indexes alias -> entry name, built once at load so
	// Lookup doesn't scan ~700 entries per aliased miss on hot
	// inventory paths. Nil (a literal-constructed catalog) falls back
	// to the linear scan.
	aliases map[string]string
	// skipped names, sorted, the entries parseCatalog moved to Unavailable
	// because this engine does not know how they install.
	skipped []string
	// Generated is the compile timestamp (RFC 3339 UTC), stamped by
	// cmd/toolcatalog.
	Generated string `json:"generated,omitempty"`
}

// maxCatalogElements bounds a catalog document's members and array elements,
// counted over the whole document: maxCatalogBytes at 16 bytes each, where
// the published catalog averages 22.
const maxCatalogElements = maxCatalogBytes / 16

// parseCatalog unmarshals a compiled catalog document, checks it with
// validateCatalog and builds the alias index. Nil entries normalize to an
// empty map (a degraded but usable catalog); a syntactically broken or
// invalid document errors, as does a repeated member or one past
// maxCatalogBytes or maxCatalogElements. An unknown member is ignored, and an
// entry with an unknown kind of source is told as one that cannot be installed
// (leaveOutUnknown): a later catalog may add both, and this engine must accept it.
func parseCatalog(data []byte) (*Catalog, error) {
	var c Catalog
	if err := jsonx.Unmarshal(data, &c, jsonx.Limits{MaxBytes: maxCatalogBytes, MaxElements: maxCatalogElements}); err != nil {
		return nil, jsonDecodeError(err)
	}
	leaveOutUnknown(&c)
	if err := validateCatalog(&c); err != nil {
		return nil, err
	}
	if c.Entries == nil {
		c.Entries = map[string]CatalogEntry{}
	}
	if c.Unavailable == nil {
		c.Unavailable = map[string]CatalogEntry{}
	}
	c.aliases = buildAliasIndex(c.Entries)
	return &c, nil
}

// leaveOutUnknown moves each entry whose source is well formed and of a kind, or
// on a release host, that this engine does not know to Unavailable, with the
// reason, so one new entry does not cost an older engine the whole catalog. It
// keeps the entry's other fields, which validateCatalog and VerifyPublished
// still judge.
func leaveOutUnknown(c *Catalog) {
	for _, name := range slices.Sorted(maps.Keys(c.Entries)) {
		e := c.Entries[name]
		kind := unknownSource(e.Source)
		if _, listed := c.Unavailable[name]; kind == "" || listed {
			continue
		}
		e.Source, e.Aqua, e.Release = "", nil, nil
		e.Reason = "its source " + kind + " needs a newer version of this app"
		if c.Unavailable == nil {
			c.Unavailable = map[string]CatalogEntry{}
		}
		c.Unavailable[name] = e
		delete(c.Entries, name)
		c.skipped = append(c.skipped, name)
	}
}

// sourceWord is the grammar of a source kind and of a release host, today's and
// any later one's.
var sourceWord = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// unknownSource is the kind of source, or the kind and host of a release, when
// they are words this engine does not know; "" for one it knows or that is no
// source.
func unknownSource(source string) string {
	kind, ref, ok := strings.Cut(source, ":")
	_, known := sourceRefGrammars[kind]
	switch {
	case !ok || ref == "" || known || kind == SourceManual || !sourceWord.MatchString(kind):
		return ""
	case strings.ContainsFunc(ref, func(r rune) bool { return r <= ' ' || r == 0x7f }):
		// No kind of source has a blank or a control character.
		return ""
	case kind != SourceRelease:
		return kind
	}
	host, repo, ok := strings.Cut(ref, "/")
	if !ok || repo == "" || host == releaseHostGitHub || host == releaseHostGitLab || !sourceWord.MatchString(host) {
		return ""
	}
	return kind + ":" + host
}

// commitPattern is a git object name, abbreviated or full (SHA-1 or SHA-256).
var commitPattern = regexp.MustCompile(`^[0-9a-fA-F]{4,64}$`)

// validateCatalog refuses a catalog with a name, alias, source or dependency
// name outside its grammar, an unavailable entry that carries a source, a
// name in both entries and unavailable, which would make Search and
// SearchUnavailable disagree about one tool, or a commit that is not hex or
// names no ref. A
// catalog is checked before the engine publishes or traverses it, so its
// names are public identifiers afterwards; an error names a key only once
// the key passed the tool-name grammar.
func validateCatalog(c *Catalog) error {
	if err := validateEntryMap("entries", c.Entries, false); err != nil {
		return err
	}
	if err := validateEntryMap("unavailable", c.Unavailable, true); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(c.Unavailable)) {
		if _, dup := c.Entries[name]; dup {
			return fmt.Errorf("unavailable.%s: the name is also in entries", name)
		}
	}
	for i, name := range slices.Sorted(maps.Keys(c.Commits)) {
		if _, ok := c.Refs[name]; !ok {
			return fmt.Errorf("commits: commit %d in sorted order names no ref", i)
		}
		if !commitPattern.MatchString(c.Commits[name]) {
			return fmt.Errorf("commits: commit %d in sorted order is not 4 to 64 hex digits", i)
		}
	}
	for i, kind := range slices.Sorted(maps.Keys(c.Backends)) {
		if !validToolName(kind) {
			return fmt.Errorf("backends: key %d in sorted order is not a source kind", i)
		}
		if !validToolName(c.Backends[kind]) {
			return fmt.Errorf("backends.%s: the provider must be a tool name, which is %s", kind, toolRefRule)
		}
	}
	return nil
}

// validateEntryMap is validateCatalog for one entry map named field.
func validateEntryMap(field string, entries map[string]CatalogEntry, unavailable bool) error {
	for i, name := range slices.Sorted(maps.Keys(entries)) {
		e := entries[name]
		if !validToolName(name) {
			return fmt.Errorf("%s: key %d in sorted order is not a valid tool name, which is %s", field, i, entryNameRule(&e))
		}
		if err := validateCatalogEntry(&e, unavailable); err != nil {
			return entryFailure(field, name, err)
		}
	}
	return nil
}

// entryNameRule is the refusal text for the key or name of e. The npm scope
// hint needs a source to move the scope into, which an unavailable entry or a
// display patch does not carry.
func entryNameRule(e *CatalogEntry) string {
	if e.Source == "" {
		return toolNameGrammar
	}
	return toolNameRule
}

// validateCatalogEntry checks one catalog or overlay entry's names, source
// shape and dependency names. An unavailable entry may carry no source.
func validateCatalogEntry(e *CatalogEntry, unavailable bool) error {
	if e.Name != "" && !validToolName(e.Name) {
		return &rowError{field: "name", err: errors.New("want " + entryNameRule(e))}
	}
	if unavailable && e.Source != "" {
		return &rowError{field: fieldSource, err: errors.New("an unavailable entry carries no source")}
	}
	if err := validateSourceShape(e.Source); err != nil {
		return &rowError{field: fieldSource, err: err}
	}
	if err := validateHeldVersion(e); err != nil {
		return err
	}
	if len(e.LspCommand) > 0 && !pathComponent(e.LspCommand[0]) {
		return &rowError{field: fieldLspCommand, err: errors.New("begins with the name of a command, not a path")}
	}
	if err := validateArgs("lsp_command", e.LspCommand); err != nil {
		return &rowError{field: fieldLspCommand, err: err}
	}
	for i, a := range e.Aliases {
		if !validToolName(a) {
			return &rowError{field: "aliases", err: fmt.Errorf("aliases[%d] is not a valid tool name, which is %s", i, toolNameGrammar)}
		}
	}
	if err := validateRequires(e.Requires); err != nil {
		return &rowError{field: "requires", err: err}
	}
	return nil
}

// entryFailure names the document path of validateCatalogEntry's refusal.
func entryFailure(field, name string, err error) error {
	if re, ok := errors.AsType[*rowError](err); ok {
		return fmt.Errorf("%s.%s.%s: %w", field, name, re.field, re.err)
	}
	return fmt.Errorf("%s.%s: %w", field, name, err)
}

// loadCatalogFile reads and parses one compiled catalog file.
func loadCatalogFile(path string) (*Catalog, error) {
	data, err := readCatalogDoc(path)
	if err != nil {
		return nil, err
	}
	return parseCatalog(data)
}

// readCatalogDoc reads a catalog, cache or overlay document of at most
// maxCatalogBytes; a FIFO or other non-regular file is refused without
// blocking. filesafe.ReadBounded refuses a relative path, which Config's
// catalog fields and ConfigDir admit, so the path is made absolute first.
func readCatalogDoc(path string) ([]byte, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, oserr.Failure("resolve the path", err)
	}
	data, err := filesafe.ReadBounded(context.Background(), abs, maxCatalogBytes)
	return data, oserr.Reduce(err)
}

// loadCatalog reads the compiled tool catalog baked into the image, or
// returns an empty one when the path is empty or the file cannot be read
// or parsed.
func loadCatalog(path string, log *slog.Logger) *Catalog {
	empty := &Catalog{Entries: map[string]CatalogEntry{}, Unavailable: map[string]CatalogEntry{}}
	if path == "" {
		return empty
	}
	c, err := loadCatalogFile(path)
	if err != nil {
		log.Warn("tools.catalog.unavailable", "detail", "The list of tools that comes with this app cannot be read.", "path", filepath.Base(path), "reason", err)
		return empty
	}
	log.Info("tools.catalog.loaded", "detail", "The list of tools is loaded.", "entries", len(c.Entries))
	c.tellSkipped(log)
	return c
}

// tooNew is what is left of skipped after the overlays, which can say how such
// a tool installs.
func (c *Catalog) tooNew() []string {
	return slices.DeleteFunc(slices.Clone(c.skipped), func(name string) bool {
		_, left := c.Unavailable[name]
		return !left
	})
}

// tellSkipped logs the entries this engine is too old for.
func (c *Catalog) tellSkipped(log *slog.Logger) {
	if names := c.tooNew(); len(names) > 0 {
		log.Warn("tools.catalog.entries_skipped", "detail", "The list of tools has entries that need a newer version of this app, and the rest is used.", "count", len(names), "first", names[0])
	}
}

// buildAliasIndex maps every alias to its entry name.
func buildAliasIndex(entries map[string]CatalogEntry) map[string]string {
	idx := make(map[string]string)
	for name := range entries {
		for _, a := range entries[name].Aliases {
			idx[a] = name
		}
	}
	return idx
}

// Lookup finds a catalog entry by name or alias.
//
// The returned entry aliases the catalog: do not mutate its slice fields (see
// [CatalogEntry]).
func (c *Catalog) Lookup(name string) (CatalogEntry, bool) {
	if e, ok := c.Entries[name]; ok {
		return e, true
	}
	if c.aliases != nil {
		if n, ok := c.aliases[name]; ok {
			return c.Entries[n], true
		}
		return CatalogEntry{}, false
	}
	for k := range c.Entries {
		if slices.Contains(c.Entries[k].Aliases, name) {
			return c.Entries[k], true
		}
	}
	return CatalogEntry{}, false
}

// searchLimit caps catalog search responses.
const searchLimit = 25

// Search ranks catalog entries against a query: exact name, name
// prefix, alias, name substring, then description substring. Empty
// query returns the featured set.
//
// The returned entries alias the catalog: do not mutate their slice fields
// (see [CatalogEntry]).
func (c *Catalog) Search(query string) []CatalogEntry {
	q := strings.TrimSpace(query)
	if q == "" {
		return c.Featured()
	}
	return rankEntries(c.Entries, q)
}

// SearchUnavailable ranks [Catalog.Unavailable] with Search's scoring, so a
// consumer can say a tool is known and why it cannot be installed. An empty
// query returns nothing: the unavailable set is not a browse surface. The
// returned entries alias the catalog: do not mutate their slice fields.
func (c *Catalog) SearchUnavailable(query string) []CatalogEntry {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil
	}
	return rankEntries(c.Unavailable, q)
}

// rankEntries scores one entry map against a query and
// returns every match, best first. Scoring and ordering are [Match] and
// [CompareRank], shared with the Debian package corpus. The cap is the
// engine's, applied after its installed filter (see cutSearch).
func rankEntries(entries map[string]CatalogEntry, q string) []CatalogEntry {
	text := newSearchText(q)
	type scored struct {
		e     CatalogEntry
		score int
	}
	var hits []scored
	for name := range entries {
		e := entries[name]
		_, score := text.match(name, e.Aliases, e.Description)
		if score == 0 {
			continue
		}
		hits = append(hits, scored{e, score})
	}
	slices.SortStableFunc(hits, func(a, b scored) int {
		return CompareRank(Rank{Name: a.e.Name, Score: a.score}, Rank{Name: b.e.Name, Score: b.score})
	})
	out := make([]CatalogEntry, 0, len(hits))
	for i := range hits {
		out = append(out, hits[i].e)
	}
	return out
}

// MatchKind names which field a search query hit, the one ranking fact a
// client cannot re-derive, since aliases do not travel on the wire. A
// description hit is the weakest and most numerous kind, so a consumer that
// groups or filters results needs to tell it from the rest.
type MatchKind string

// The kinds, ordered by how strongly they answer the query.
const (
	// MatchNone is the zero value: the query hit nothing, or there was
	// no query to hit anything with.
	MatchNone MatchKind = ""
	// MatchName is a hit on the entry's own name.
	MatchName MatchKind = "name"
	// MatchAlias is a hit on one of the entry's aliases.
	MatchAlias MatchKind = "alias"
	// MatchDescription is a hit on the description only.
	MatchDescription MatchKind = "description"
)

// Match reports how query hits an entry, and how strongly, on the one scale
// every corpus shares, so a merged list sorts on it directly (see
// [CompareRank]). The query is looked for as it is typed, without case and
// accents, and then word by word: every word must stand in the name, an alias
// or the description, and the weakest hit counts. What stands in double quotes
// is one word. Pass nil aliases for a corpus that has none. Score 0 means no
// match and pairs with MatchNone, and an empty query scores 0;
// [Catalog.Search] answers that query with the featured set instead.
func Match(name string, aliases []string, description, query string) (kind MatchKind, score int) {
	text := newSearchText(query)
	return text.match(name, aliases, description)
}

// searchText is a query, folded, and its words.
type searchText struct {
	whole string
	words []string
}

func newSearchText(query string) searchText {
	t := searchText{whole: strings.TrimSpace(textfold.Fold(query))}
	for rest := t.whole; rest != ""; rest = strings.TrimSpace(rest) {
		end := strings.IndexFunc(rest, unicode.IsSpace)
		if end < 0 {
			end = len(rest)
		}
		word, after := rest[:end], rest[end:]
		if rest[0] == '"' {
			if piece, behind, closed := strings.Cut(rest[1:], `"`); closed {
				word, after = strings.TrimSpace(piece), behind
			}
		}
		if word != "" {
			t.words = append(t.words, word)
		}
		rest = after
	}
	slices.Sort(t.words)
	t.words = slices.Compact(t.words)
	return t
}

func (t *searchText) match(name string, aliases []string, description string) (kind MatchKind, score int) {
	if len(t.words) == 0 {
		return MatchNone, 0
	}
	name, description = textfold.Fold(name), textfold.Fold(description)
	if kind, score = matchWord(name, aliases, description, t.whole); score > 0 {
		return kind, score
	}
	for i, word := range t.words {
		k, s := matchWord(name, aliases, description, word)
		if s == 0 {
			return MatchNone, 0
		}
		if i == 0 || s < score {
			kind, score = k, s
		}
	}
	if len(t.words) > 1 {
		score /= 2 // below a text that has the words as they are typed
	}
	return kind, score
}

// matchWord is match for one word; name and description are folded.
func matchWord(name string, aliases []string, description, word string) (kind MatchKind, score int) {
	switch {
	case name == word:
		return MatchName, 100
	case strings.HasPrefix(name, word):
		return MatchName, 80
	}
	inAlias := false
	for _, a := range aliases {
		alias := textfold.Fold(a)
		if alias == word {
			return MatchAlias, 90
		}
		if strings.HasPrefix(alias, word) {
			return MatchAlias, 70
		}
		inAlias = inAlias || strings.Contains(alias, word)
	}
	if strings.Contains(name, word) {
		return MatchName, 50
	}
	if strings.Contains(description, word) {
		return MatchDescription, 20
	}
	if inAlias {
		return MatchAlias, 20
	}
	return MatchNone, 0
}

// Rank is a scored hit's ordering key: what [CompareRank] needs and
// nothing else, so the same comparison serves corpora with different hit
// types.
type Rank struct {
	Name  string
	Score int
}

// CompareRank orders two scored hits: score descending, then name length
// ascending, then name ascending. The catalog, the Debian list and a merged
// response all order by it. The length tie-break is load-bearing: every
// prefix match scores alike, and by name alone `python3` ranked 909th of
// 6,607 Debian trixie hits for "python"; with it, 1st.
func CompareRank(a, b Rank) int {
	return cmp.Or(
		cmp.Compare(b.Score, a.Score),
		cmp.Compare(len(a.Name), len(b.Name)),
		cmp.Compare(a.Name, b.Name),
	)
}

// Featured returns the curated starter set (empty-state content),
// sorted by name.
//
// The returned entries alias the catalog: do not mutate their slice fields
// (see [CatalogEntry]).
func (c *Catalog) Featured() []CatalogEntry {
	var out []CatalogEntry
	for k := range c.Entries {
		if c.Entries[k].Featured {
			out = append(out, c.Entries[k])
		}
	}
	slices.SortFunc(out, func(a, b CatalogEntry) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// ParseRequireList extracts tool names from a requirements list: one
// name per line, # comments and blank lines ignored — the shape
// required-tools.txt files use across the cplieger repos (cmd/toolcatalog verify
// reads the same format). Shared here so consumers embedding their list
// for CatalogRefresh.Require parse it identically to the build gate.
func ParseRequireList(raw string) []string {
	var names []string
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		names = append(names, line)
	}
	return names
}

// VerifyCatalog checks, offline, that the catalog is one the engine would
// load, by the rules the engine applies when it loads one, and that every
// required name resolves to
// install knowledge the engine can act on (for aqua, every variant on linux
// amd64 and arm64, see AquaPackage.Verify).
// The structural refusal comes first, then one error per failing name; a
// required name outside the tool-name grammar is reported by its index. Nil
// means the catalog satisfies the requirement set.
func VerifyCatalog(c *Catalog, require []string) []error {
	var errs []error
	if err := validateCatalog(c); err != nil {
		errs = append(errs, err)
	}
	return append(errs, verifyRequired(c, require)...)
}

// VerifyPublished refuses a catalog in which any entry, installable or
// unavailable, carries a manual source or a nonempty install, uninstall,
// probe, version_args or lsp_command field: the engine runs those, so a downloaded
// catalog may not supply them. It judges the document as published,
// before any overlay. The error names the field and the entry, or the
// entry's position when its key is not a tool name.
func VerifyPublished(c *Catalog) error {
	for _, m := range []struct {
		entries map[string]CatalogEntry
		field   string
	}{{c.Entries, "entries"}, {c.Unavailable, "unavailable"}} {
		for i, name := range slices.Sorted(maps.Keys(m.entries)) {
			e := m.entries[name]
			field := commandField(&e)
			switch {
			case field == "":
			case !validToolName(name):
				return fmt.Errorf("%s: key %d in sorted order carries %s, which only a local overlay may supply", m.field, i, field)
			default:
				return fmt.Errorf("%s.%s.%s: only a local overlay may supply commands", m.field, name, field)
			}
		}
	}
	return nil
}

// commandField names the first field of e that makes the engine run a
// publisher-supplied command, or "" when it has none.
func commandField(e *CatalogEntry) string {
	switch {
	case e.Source == SourceManual:
		return fieldSource
	case e.Install != "":
		return fieldInstall
	case e.Uninstall != "":
		return "uninstall"
	case e.Probe != "":
		return "probe"
	case len(e.VersionArgs) > 0:
		return "version_args"
	case len(e.LspCommand) > 0:
		return fieldLspCommand
	}
	return ""
}

// verifyRequired is VerifyCatalog's per-name half, for a catalog that
// already passed validateCatalog.
func verifyRequired(c *Catalog, require []string) []error {
	var errs []error
	for i, name := range require {
		if !validToolName(name) {
			errs = append(errs, fmt.Errorf("require[%d] is not a valid tool name, which is %s", i, toolRefRule))
			continue
		}
		if err := verifyEntry(c, name); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errs
}

func verifyEntry(c *Catalog, name string) error {
	e, ok := c.Lookup(name)
	if !ok {
		return missingEntryReason(c, name)
	}
	if e.Source == "" {
		return errors.New("catalog entry has no source")
	}
	kind, _, _ := strings.Cut(e.Source, ":")
	switch kind {
	case "aqua":
		return verifyAquaEntry(&e)
	case "manual":
		if strings.TrimSpace(e.Install) == "" {
			return errors.New("manual source without an install command")
		}
	}
	return nil
}

// missingEntryReason explains a name Lookup did not answer for.
//
// A required name that compiled into Unavailable is a REQUIREMENT
// failure, not a missing name, and saying so is the difference between
// "the registry renamed it" and "the registry stopped giving us a way to
// install it". Without that distinction the floor gate weakens silently
// the moment a required tool's backend changes upstream.
func missingEntryReason(c *Catalog, name string) error {
	u, ok := c.Unavailable[name]
	switch {
	case !ok:
		return errors.New("not in the catalog")
	case u.Reason != "":
		return fmt.Errorf("no install source (%s)", textsafe.SanitizeSingleLine(u.Reason))
	default:
		return errors.New("no install source")
	}
}

// verifyAquaEntry checks the half of an entry only an aqua source has: an
// embedded definition whose templates parse and which AquaPackage.Verify
// accepts with a version installing on both architectures.
func verifyAquaEntry(e *CatalogEntry) error {
	if e.Aqua == nil {
		return errors.New("aqua source without an embedded definition")
	}
	if err := e.Aqua.CheckTemplates(); err != nil {
		return err
	}
	return e.Aqua.Verify(goarchAMD64, goarchARM64)
}

// overlayDoc is an overlay document: entries keyed by tool name. An
// entry with a source replaces/creates the whole catalog entry; an
// entry without one patches the fields mergeOverlayEntry merges onto the
// compiled entry.
type overlayDoc struct {
	Entries map[string]CatalogEntry
}

// decodeOverlay decodes an overlay document, ignoring one leading UTF-8
// byte-order mark. A repeated or unknown member is refused, since a hand edit
// would otherwise lose what it says in silence; _comment is free text at the
// top and in an entry, and upstream is for a program that raises an entry's
// version, such as Renovate. A refusal names no byte of the document: an
// overlay can name private tools.
func decodeOverlay(data []byte) (overlayDoc, error) {
	type entry struct {
		Comment  json.RawMessage `json:"_comment"`
		Upstream json.RawMessage `json:"upstream"`
		CatalogEntry
	}
	var doc struct {
		Comment json.RawMessage  `json:"_comment"`
		Entries map[string]entry `json:"entries"`
	}
	lim := jsonx.Limits{MaxBytes: maxCatalogBytes, MaxElements: maxCatalogElements, RefuseUnknownFields: true}
	if err := jsonx.Unmarshal(stripBOM(data), &doc, lim); err != nil {
		if at, ok := errors.AsType[*jsonx.Error](err); ok && at.Kind == jsonx.UnknownField {
			return overlayDoc{}, fmt.Errorf("a word the overlay format does not know, at byte %d", at.Offset)
		}
		return overlayDoc{}, jsonDecodeError(err)
	}
	if doc.Entries == nil {
		return overlayDoc{}, errors.New("no entries object")
	}
	ov := overlayDoc{Entries: make(map[string]CatalogEntry, len(doc.Entries))}
	for name := range doc.Entries {
		ov.Entries[name] = doc.Entries[name].CatalogEntry
	}
	return ov, nil
}

// ApplyOverlay merges one overlay JSON document into the catalog, ignoring one
// leading UTF-8 byte-order mark. An error leaves c as it was.
//
// resolveAqua loads the aqua definition a source-bearing `aqua:` entry does
// not embed; pass one only with a registry checkout, as cmd/toolcatalog does.
// With nil, such an entry must carry its definition, and a display-field
// patch needs none.
func ApplyOverlay(c *Catalog, data []byte, resolveAqua func(ref string) (*AquaPackage, error)) error {
	ov, err := decodeOverlay(data)
	if err != nil {
		return err
	}
	return applyOverlayDoc(c, ov, resolveAqua)
}

// applyOverlayDoc is ApplyOverlay's core over a parsed document. The whole
// document is checked before the first merge or resolver call, and it merges
// into copies, so a failure changes nothing.
func applyOverlayDoc(c *Catalog, ov overlayDoc, resolveAqua func(ref string) (*AquaPackage, error)) error {
	if err := validateEntryMap("entries", ov.Entries, false); err != nil {
		return err
	}
	entries, unavailable := maps.Clone(c.Entries), maps.Clone(c.Unavailable)
	for name := range ov.Entries {
		patch := ov.Entries[name]
		if patch.Source == "" {
			if err := mergePatch(entries, unavailable, name, &patch); err != nil {
				return err
			}
			continue
		}
		if err := overlayReplaceEntry(name, &patch, resolveAqua); err != nil {
			return err
		}
		entries[name] = patch
		// An overlay-supplied source (node, go, java, rust, glab revived
		// from mise core:/gitlab: drops) must not leave the name in BOTH
		// maps, or Search and SearchUnavailable disagree about it.
		delete(unavailable, name)
	}
	c.Entries, c.Unavailable = entries, unavailable
	// Overlay entries may add names and aliases; rebuild the index.
	c.aliases = buildAliasIndex(c.Entries)
	return nil
}

// mergePatch merges a source-less patch into whichever map holds the name. An
// unavailable entry is patchable too: its description is what a consumer shows
// beside the reason, and refusing here would make an overlay's currency depend
// on whether the registry happened to compile that tool this week.
func mergePatch(entries, unavailable map[string]CatalogEntry, name string, patch *CatalogEntry) error {
	in := entries
	cur, ok := in[name]
	if !ok {
		in = unavailable
		if cur, ok = in[name]; !ok {
			return fmt.Errorf("overlay patches unknown tool %q", name)
		}
	}
	mergeOverlayEntry(&cur, patch)
	if err := validateHeldVersion(&cur); err != nil {
		return entryFailure("entries", name, err)
	}
	in[name] = cur
	return nil
}

// heldVersion is the version c holds name's row t at, "" for none
// (CatalogEntry.Version). An entry of another source than the row's says
// nothing about it, as in mergeCatalogDefaults. A disabled or manual row has no
// update, and an unpinned apt: row follows apt's candidate. For a row the user
// pinned it is what an update by name goes to, and the only thing offered.
func (c *Catalog) heldVersion(name string, t *Tool) string {
	kind := sourceKind(t.Source)
	if t.Disabled || kind == SourceManual || kind == SourceApt {
		return ""
	}
	if entry, ok := c.Lookup(name); ok && entry.Source == t.Source {
		return entry.Version
	}
	return ""
}

// validateHeldVersion checks a version its entry's source would refuse, and
// for a patch, which has none, one that every source would.
func validateHeldVersion(e *CatalogEntry) error {
	if e.Version == "" || validVersion(e.Source, e.Version) {
		return nil
	}
	return &rowError{field: "version", err: versionRejected(e.Source)}
}

// overlayReplaceEntry finalizes a source-bearing overlay entry in
// place: stamps the name and resolves a bare aqua: source into an
// embedded definition via the hook (compile time) or refuses (runtime,
// nil hook).
func overlayReplaceEntry(name string, patch *CatalogEntry, resolveAqua func(ref string) (*AquaPackage, error)) error {
	patch.Name = name
	ref, isAqua := strings.CutPrefix(patch.Source, "aqua:")
	if !isAqua || patch.Aqua != nil {
		return nil
	}
	if resolveAqua == nil {
		return fmt.Errorf("overlay %q: aqua source without an embedded definition", name)
	}
	aq, err := resolveAqua(ref)
	if err != nil {
		// The resolver's text can quote the unvalidated ref; its error stays
		// reachable through errors.As.
		return weburl.Fixed(fmt.Sprintf("overlay %q: aqua definition not resolved", name), err)
	}
	patch.Aqua = aq
	return nil
}

// mergeOverlayEntry patches a compiled entry with the overlay's display
// fields and its essential mark.
//
// Every field of [CatalogEntry] is either merged here or listed as a
// deliberate omission in mergeOverlayEntry's completeness test, which
// fails when the struct gains a field with no decision recorded.
func mergeOverlayEntry(cur, patch *CatalogEntry) {
	if patch.Featured {
		cur.Featured = true
	}
	if patch.Essential {
		cur.Essential = true
	}
	if patch.Lsp {
		cur.Lsp = true
	}
	if patch.LspCommand != nil {
		cur.LspCommand = patch.LspCommand
	}
	if patch.Description != "" {
		cur.Description = patch.Description
	}
	if patch.Requires != nil {
		cur.Requires = patch.Requires
	}
	if patch.Probe != "" {
		cur.Probe = patch.Probe
	}
	if patch.Version != "" {
		cur.Version = patch.Version
	}
}
