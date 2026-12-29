// Command toolcatalog compiles a toolbelt tool catalog from registry
// data (the mise + aqua-registry projects, both MIT) into one
// tool-catalog.json an Engine loads read-only, and verifies a compiled
// catalog against a consumer's required tool set. It is a REFERENCE
// with no curated entry set of its own; a consumer's bundled tools
// reach the engine via Config.CatalogOverlays, or -overlay here.
//
//	go run github.com/cplieger/toolbelt/v3/cmd/toolcatalog@<tag> \
//	    -mise <mise-repo>/registry -aqua <aqua-registry-repo>/pkgs \
//	    [-overlay bundled-tools.json] -refs mise=<tag>@<commit>,aqua=<tag>@<commit> \
//	    -out tool-catalog.json
//
//	go run github.com/cplieger/toolbelt/v3/cmd/toolcatalog@<tag> \
//	    verify -catalog tool-catalog.json -require required-tools.txt \
//	        [-overlay bundled-tools.json]
//
//	GITHUB_TOKEN=... go run github.com/cplieger/toolbelt/v3/cmd/toolcatalog@<tag> \
//	    try -catalog tool-catalog.json -part 3 -parts 28 -out tries.json
//
// The last one installs a part of the catalog's tools for real, each into an empty
// place, and writes what came of it. It runs every program it installs.
package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/toolbelt/v3"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
	"go.yaml.in/yaml/v4"
	"golang.org/x/mod/module"
)

func main() {
	log.SetOutput(stderr)
	command := ""
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	switch command {
	case "verify":
		runVerify(os.Args[2:])
	case "try":
		runTry(os.Args[2:])
	default:
		runCompile(os.Args[1:])
	}
}

// stderr and stdout are the program's only writers. Operator paths, registry
// and overlay data and decoder text reach them, so each line is cleaned
// before it reaches the terminal.
var (
	stderr io.Writer = terminalWriter{os.Stderr}
	stdout io.Writer = terminalWriter{os.Stdout}
)

// terminalWriter replaces every control, bidi and line-separator rune but the
// newline and the tab (flag's usage layout) with a space.
type terminalWriter struct{ w io.Writer }

func (t terminalWriter) Write(p []byte) (int, error) {
	clean := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !textsafe.IsUnsafeSingleLine(r) {
			return r
		}
		return ' '
	}, string(p))
	if _, err := io.WriteString(t.w, clean); err != nil {
		return 0, err
	}
	return len(p), nil
}

// multiFlag collects repeated -overlay values.
type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func runCompile(args []string) {
	fl := flag.NewFlagSet("compile", flag.ContinueOnError)
	miseDir := fl.String("mise", "", "path to the mise registry dir that holds registry/*.toml")
	aquaDir := fl.String("aqua", "", "path to the aqua-registry pkgs dir")
	var overlays multiFlag
	fl.Var(&overlays, "overlay", "bundled-tools JSON path, repeatable, merged in order over the registry data")
	refsFlag := fl.String("refs", "", "comma-separated name=<tag>@<commit> pairs recorded in the catalog")
	outPath := fl.String("out", "tool-catalog.json", "output path")
	parseFlags(fl, args)
	if *miseDir == "" || *aquaDir == "" {
		log.Fatal("toolcatalog: -mise and -aqua are required")
	}

	refs, commits, err := parseRefs(*refsFlag)
	if err != nil {
		fatalf("toolcatalog: -refs: %v", err)
	}
	catalog := &toolbelt.Catalog{
		Refs:        refs,
		Commits:     commits,
		Generated:   time.Now().UTC().Format(time.RFC3339),
		Licenses:    loadRegistryLicenses(*miseDir, *aquaDir),
		Entries:     map[string]toolbelt.CatalogEntry{},
		Unavailable: map[string]toolbelt.CatalogEntry{},
		Backends:    toolbelt.DefaultBackends(),
	}
	stats := compileMiseEntries(catalog, *miseDir, *aquaDir)

	resolver := func(ref string) (*toolbelt.AquaPackage, error) { return loadAquaDef(*aquaDir, ref) }
	for _, ov := range overlays {
		data, err := os.ReadFile(ov)
		if err != nil {
			fatalf("toolcatalog: overlay %s: %v", fileName(ov), oserr.Reduce(err))
		}
		if err := toolbelt.ApplyOverlay(catalog, data, resolver); err != nil {
			fatalf("toolcatalog: overlay %s: %v", fileName(ov), err)
		}
	}

	if err := catalogInvariants(catalog); err != nil {
		fatalf("toolcatalog: %v", err)
	}
	writeCatalog(catalog, *outPath, stats)
}

// loadRegistryLicenses reads both registries' LICENSE files, one level
// above their pkgs/registry dirs. MIT requires the notice to travel
// with copies, so a missing file fails the compile rather than shipping
// a non-compliant artifact.
func loadRegistryLicenses(miseDir, aquaDir string) map[string]string {
	out := map[string]string{}
	for name, dir := range map[string]string{"mise": miseDir, "aqua-registry": aquaDir} {
		data, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Clean(dir)), "LICENSE"))
		if err != nil {
			fatalf("toolcatalog: %s LICENSE: %v (MIT notices must travel with the compiled catalog)", name, oserr.Reduce(err))
		}
		out[name] = string(data)
	}
	return out
}

func runVerify(args []string) {
	fl := flag.NewFlagSet("verify", flag.ContinueOnError)
	catalogPath := fl.String("catalog", "tool-catalog.json", "compiled catalog to verify")
	requirePath := fl.String("require", "", "requirements file with one tool name per line and # comments")
	var overlays multiFlag
	fl.Var(&overlays, "overlay", "bundled-tools JSON to merge before verifying, repeatable")
	parseFlags(fl, args)
	if *requirePath == "" {
		log.Fatal("toolcatalog verify: -require is required")
	}
	catalog := readCatalog(*catalogPath)
	if err := toolbelt.VerifyPublished(catalog); err != nil {
		fatalf("toolcatalog verify: %s: %v", fileName(*catalogPath), err)
	}
	// The engine loads the document as published, before any overlay, so
	// an overlay must not be able to repair what it would refuse.
	if errs := toolbelt.VerifyCatalog(catalog, nil); len(errs) > 0 {
		fatalf("toolcatalog verify: %s: %v", fileName(*catalogPath), errors.Join(errs...))
	}
	// A nil aqua resolver, as at run time, so an overlay with a bare aqua:
	// source fails here, at build time, rather than at a consumer's start,
	// where the engine logs it and leaves that file out.
	for _, ov := range overlays {
		data, err := os.ReadFile(ov)
		if err != nil {
			fatalf("toolcatalog verify: bundled tools %s: %v", fileName(ov), oserr.Reduce(err))
		}
		if err := toolbelt.ApplyOverlay(catalog, data, nil); err != nil {
			fatalf("toolcatalog verify: bundled tools %s: %v", fileName(ov), err)
		}
	}
	names := readRequirements(*requirePath)
	if errs := toolbelt.VerifyCatalog(catalog, names); len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintf(stderr, "toolcatalog verify: %v\n", e)
		}
		os.Exit(1)
	}
	fmt.Fprintf(stdout, "toolcatalog verify: %d required tools resolve in %s, which has %d entries\n",
		len(names), fileName(*catalogPath), len(catalog.Entries))
}

func readCatalog(path string) *toolbelt.Catalog {
	data, err := os.ReadFile(path)
	if err != nil {
		fatalf("toolcatalog verify: read catalog %s: %v", fileName(path), oserr.Reduce(err))
	}
	var c toolbelt.Catalog
	if err := json.Unmarshal(data, &c); err != nil {
		fatalf("toolcatalog verify: parse catalog %s: %v", fileName(path), err)
	}
	if c.Entries == nil {
		fatalf("toolcatalog verify: catalog %s has no entries", fileName(path))
	}
	return &c
}

func readRequirements(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		fatalf("toolcatalog verify: read requirements %s: %v", fileName(path), oserr.Reduce(err))
	}
	var names []string
	// A leading byte-order mark is not a name: an editor may save one.
	for line := range strings.SplitSeq(strings.TrimPrefix(string(data), "\ufeff"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		names = append(names, line)
	}
	if len(names) == 0 {
		fatalf("toolcatalog verify: requirements file %s lists no tools", fileName(path))
	}
	return names
}

// compileStats counts the outcome of a catalog compile run.
type compileStats struct{ tools, aquaBacked, unavailable, foreign int }

// compileMiseEntries walks the mise registry, compiling each usable
// tool into the catalog and recording the rest.
//
// A tool with no usable backend is NOT discarded: it lands in
// catalog.Unavailable with the backend that defeated it, so a consumer
// can answer "we know this tool and cannot install it" instead of
// returning nothing for a name the user can see in the registry. Only
// entries that are not for linux at all are dropped outright, since
// nothing here could ever install them.
func compileMiseEntries(catalog *toolbelt.Catalog, miseDir, aquaDir string) compileStats {
	var stats compileStats
	entries, err := os.ReadDir(miseDir)
	if err != nil {
		fatalf("toolcatalog: read mise registry: %v", oserr.Reduce(err))
	}
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".toml") {
			continue
		}
		name := strings.TrimSuffix(de.Name(), ".toml")
		entry, outcome, cerr := compileEntry(miseDir, aquaDir, name)
		if cerr != nil {
			fatalf("toolcatalog: %s: %v", name, cerr)
		}
		switch outcome.kind {
		case outcomeCompiled:
			catalog.Entries[name] = entry
			stats.tools++
			if strings.HasPrefix(entry.Source, "aqua:") {
				stats.aquaBacked++
			}
		case outcomeUnavailable:
			entry.Reason = outcome.reason
			catalog.Unavailable[name] = entry
			stats.unavailable++
		case outcomeForeign:
			stats.foreign++
		}
	}
	return stats
}

// catalogInvariants reports why the compiled catalog is implausibly small or
// self-contradictory, or nil when it holds.
func catalogInvariants(catalog *toolbelt.Catalog) error {
	// The engine's own load check, first: the messages below name entry
	// keys, which it guarantees are tool names.
	if errs := toolbelt.VerifyCatalog(catalog, nil); len(errs) > 0 {
		return errors.Join(errs...)
	}
	// Build invariants: a Renovate ref bump that guts the catalog must
	// fail loudly, not ship. Floor chosen well under the current ~720
	// but far above any plausible healthy shrink.
	const minEntries = 400
	if len(catalog.Entries) < minEntries {
		return fmt.Errorf("only %d installable entries compiled (< %d): registry format drift?",
			len(catalog.Entries), minEntries)
	}
	// The other direction is a real failure too, and it is the one a naive
	// reading misses: if the compiler suddenly resolves everything, the
	// likelier cause is that backend classification broke and every entry
	// fell into one bucket. ~200 tools have no install source on any
	// healthy day.
	if len(catalog.Backends) == 0 {
		return errors.New("catalog carries no backends map: the engine would fall back " +
			"to its built-in defaults, which is the coupling this field exists to remove")
	}
	const minUnavailable = 50
	if len(catalog.Unavailable) < minUnavailable {
		return fmt.Errorf("only %d unavailable entries recorded (< %d): backend classification drift?",
			len(catalog.Unavailable), minUnavailable)
	}
	for name := range catalog.Entries {
		e := catalog.Entries[name]
		if e.Source == "" {
			return fmt.Errorf("installable entry %q has no source", name)
		}
	}
	for name := range catalog.Unavailable {
		u := catalog.Unavailable[name]
		if u.Reason == "" {
			return fmt.Errorf("unavailable entry %q carries no reason", name)
		}
	}
	return nil
}

// writeCatalog marshals the catalog to outPath and prints a summary.
func writeCatalog(catalog *toolbelt.Catalog, outPath string, stats compileStats) {
	data, err := json.Marshal(catalog)
	if err != nil {
		fatalf("toolcatalog: marshal: %v", err)
	}
	if err := os.WriteFile(outPath, data, 0o600); err != nil {
		fatalf("toolcatalog: write %s: %v", fileName(outPath), oserr.Reduce(err))
	}
	fmt.Fprintf(stdout, "toolcatalog: %d tools, %d of them aqua-backed, %d unavailable, %d non-linux, written to %s (%d KB)\n",
		stats.tools, stats.aquaBacked, stats.unavailable, stats.foreign, fileName(outPath), len(data)/1024)
}

// parseFlags parses args as flag.ExitOnError does.
func parseFlags(fl *flag.FlagSet, args []string) {
	fl.SetOutput(io.Discard)
	err := fl.Parse(args)
	if err == nil {
		return
	}
	fl.SetOutput(stderr)
	if errors.Is(err, flag.ErrHelp) {
		fl.Usage()
		os.Exit(0)
	}
	// flag's own text quotes the argument, which can hold anything.
	fmt.Fprintln(stderr, "toolcatalog: invalid flag or missing flag argument")
	fl.Usage()
	os.Exit(2)
}

// fileName names a file the developer passed by its last element, never by
// the directory it was given in.
func fileName(path string) string {
	if name := filepath.Base(path); name != string(filepath.Separator) {
		return name
	}
	return "the filesystem root"
}

// fatalf exits with the formatted line on one line of stderr.
func fatalf(format string, args ...any) {
	log.Fatal(strings.ReplaceAll(fmt.Sprintf(format, args...), "\n", " "))
}

// parseRefs reads name=<tag>@<commit> pairs into the tags and the commits
// by name. The commit is split at the last "@", since a commit is hex and a
// tag may hold one.
func parseRefs(s string) (refs, commits map[string]string, err error) {
	refs, commits = map[string]string{}, map[string]string{}
	if strings.TrimSpace(s) == "" {
		return refs, commits, nil
	}
	for i, pair := range strings.Split(s, ",") {
		name, ref, _ := strings.Cut(strings.TrimSpace(pair), "=")
		at := strings.LastIndex(ref, "@")
		if name == "" || at <= 0 || strings.ContainsFunc(name+ref, unicode.IsSpace) {
			return nil, nil, fmt.Errorf("pair %d is not name=<tag>@<commit>", i+1)
		}
		if _, dup := refs[name]; dup {
			return nil, nil, fmt.Errorf("pair %d repeats a name", i+1)
		}
		tag, commit := ref[:at], ref[at+1:]
		one := &toolbelt.Catalog{Refs: map[string]string{name: tag}, Commits: map[string]string{name: commit}}
		if errs := toolbelt.VerifyCatalog(one, nil); len(errs) > 0 {
			return nil, nil, fmt.Errorf("pair %d: %w", i+1, errors.Join(errs...))
		}
		refs[name], commits[name] = tag, commit
	}
	return refs, commits, nil
}

// miseTool is the subset of a mise registry/<name>.toml we consume.
// The backends array holds strings or tables ({backend = "...", os =
// [...]}), so it decodes as []any and is coerced below.
type miseTool struct {
	Backends    []any    `toml:"backends"`
	Description string   `toml:"description"`
	Aliases     []string `toml:"aliases"`
	OS          []string `toml:"os"`
	Bins        []string `toml:"bins"`
}

// outcomeKind is what compileEntry decided about one registry entry.
type outcomeKind int

const (
	outcomeCompiled    outcomeKind = iota // a supported backend resolved
	outcomeUnavailable                    // linux-capable, no supported backend
	outcomeForeign                        // not for linux at all
)

// outcome pairs the decision with the backend that produced it. reason
// is set only for outcomeUnavailable and is the string a consumer shows.
type outcome struct {
	reason string
	kind   outcomeKind
}

// linuxCapable reports whether a mise entry's `os` list admits linux.
//
// Matching is by PREFIX, not equality: the registry writes both `linux`
// and platform-qualified forms such as `linux-x64`, and an equality test
// drops the qualified ones as foreign. Measured on mise c2a0cb9,
// `android-cli` is dropped that way while declaring linux support. An
// absent or empty list means no restriction.
func linuxCapable(list []string) bool {
	if len(list) == 0 {
		return true
	}
	for _, v := range list {
		if v == "linux" || strings.HasPrefix(v, "linux-") {
			return true
		}
	}
	return false
}

// compileEntry builds one catalog entry from a mise registry file,
// resolving the first backend the engine supports. The outcome says
// whether it compiled, is unavailable (linux-capable, no usable
// backend), or is not for linux at all. The entry is populated in every
// case except a hard error, so an unavailable tool still carries its
// description and aliases.
func compileEntry(miseDir, aquaDir, name string) (toolbelt.CatalogEntry, outcome, error) {
	var mt miseTool
	if _, err := toml.DecodeFile(filepath.Join(miseDir, name+".toml"), &mt); err != nil {
		return toolbelt.CatalogEntry{}, outcome{}, &defError{err, "mise registry file does not parse" + tomlLine(err)}
	}
	if !linuxCapable(mt.OS) {
		return toolbelt.CatalogEntry{}, outcome{kind: outcomeForeign}, nil
	}
	entry := toolbelt.CatalogEntry{
		Name:        name,
		Description: strings.TrimSpace(mt.Description),
		Aliases:     mt.Aliases,
	}
	// The first backend that names a reason is the one reported: it is the
	// registry's own preference, so it is the answer to "why can this not
	// be installed" that matches what a user reads upstream.
	var firstReason string
	for _, raw := range mt.Backends {
		backend := backendString(raw)
		if backend == "" {
			firstReason = cmp.Or(firstReason, "no linux platform")
			continue
		}
		source, aq, err := resolveBackend(aquaDir, backend)
		if skip, reason := backendSkip(backend, err); skip {
			firstReason = cmp.Or(firstReason, reason)
			continue
		}
		if err != nil {
			// Unreadable/unparseable definition = registry format
			// drift. FAIL the build so a Renovate ref bump can't ship
			// a silently shrunken catalog.
			return toolbelt.CatalogEntry{}, outcome{}, fmt.Errorf("backend %s: %w", backendLabel(backend), err)
		}
		entry.Source = source
		entry.Aqua = aq
		if strings.HasPrefix(source, toolbelt.SourceRelease+":") {
			entry.Release = releaseHints(name, mt.Bins, backendOptions(raw))
		}
		if entry.Description == "" && aq != nil {
			entry.Description = firstLine(aq.Description)
		}
		return entry, outcome{kind: outcomeCompiled}, nil
	}
	return entry, outcome{
		kind:   outcomeUnavailable,
		reason: cmp.Or(firstReason, "no backends declared"),
	}, nil
}

// backendSkip separates the two resolve failures that mean "try the next
// backend" from the one that means the registry's format has drifted.
// The reason it returns is what a consumer reads as the explanation for
// an unavailable tool, so it names the backend, or the aqua type the
// compiler cannot install, rather than the error.
func backendSkip(backend string, err error) (skip bool, reason string) {
	if te, ok := errors.AsType[*typeError](err); ok {
		return true, te.reason
	}
	if ve, ok := errors.AsType[*verifyError](err); ok {
		return true, backendLabel(backend) + ": " + strings.TrimPrefix(ve.err.Error(), "aqua: ")
	}
	switch {
	case errors.Is(err, errUnsupported):
		// A deliberately unsupported backend kind.
		return true, backendLabel(backend)
	case errors.Is(err, fs.ErrNotExist):
		// The mise entry references an aqua package the pinned
		// aqua-registry ref doesn't have (the two registries move
		// independently).
		return true, backendLabel(backend) + " (not in the pinned aqua registry)"
	default:
		return false, ""
	}
}

// backendKinds are the mise backend kinds a displayed backend may name.
var backendKinds = []string{
	"aqua", "asdf", "cargo", "conda", "core", "dotnet", "gem", "github",
	"gitlab", "go", aquaTypeHTTP, "npm", "pipx", "spm", "ubi", "vfox",
}

// backendLabel is a mise backend as a reason or diagnostic shows it: an
// allowlisted kind and its ref without options, the ref only when it is
// plain path text. Registry and overlay data can carry a URL with a
// credential in a backend's options or ref.
func backendLabel(backend string) string {
	kind, ref, _ := strings.Cut(backend, ":")
	if !slices.Contains(backendKinds, kind) {
		return "unsupported backend"
	}
	if i := strings.IndexByte(ref, '['); i >= 0 {
		ref = ref[:i]
	}
	if ref == "" || len(ref) > 128 || strings.ContainsFunc(ref, notRefRune) || strings.HasPrefix(ref, "/") || slices.Contains(strings.Split(ref, "/"), "..") {
		return kind + " backend with an unprintable ref"
	}
	return kind + ":" + ref
}

func notRefRune(r rune) bool {
	return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("-._/@", r)
}

// backendOptions returns a table-form backend's options map, or nil for
// the string form which carries none.
func backendOptions(raw any) map[string]any {
	if v, ok := raw.(map[string]any); ok {
		if o, ok := v["options"].(map[string]any); ok {
			return o
		}
	}
	return nil
}

// releaseHints reads the install hints a registry entry carries for a
// release-backed tool: the top-level `bins` field plus the file-location
// options on the github/gitlab backend. Only the four fields
// toolbelt.ReleaseHints acts on; asset_pattern and rename_exe are
// deliberately not read (see that type for why).
func releaseHints(name string, bins []string, opts map[string]any) *toolbelt.ReleaseHints {
	str := func(k string) string {
		if opts == nil {
			return ""
		}
		v, _ := opts[k].(string)
		return strings.TrimSpace(v)
	}
	h := &toolbelt.ReleaseHints{
		Matching: str("matching"),
		Bins:     releaseBins(name, bins),
		Bin:      str("bin"),
		BinPath:  str("bin_path"),
	}
	if h.IsZero() {
		return nil
	}
	return h
}

// releaseBins normalizes the registry's binary list, returning nil when
// it only repeats the tool's own name (the installer's default), which
// would otherwise put ~112 redundant lists in the catalog.
func releaseBins(name string, bins []string) []string {
	out := make([]string, 0, len(bins))
	for _, b := range bins {
		if b = strings.TrimSpace(b); b != "" {
			out = append(out, b)
		}
	}
	if len(out) == 0 || slices.Equal(out, []string{name}) {
		return nil
	}
	// Sorted so the catalog is byte-stable across registry edits that only
	// reorder the list, and deduplicated because a repeated name would
	// publish the same symlink twice.
	slices.Sort(out)
	return slices.Compact(out)
}

// backendString extracts the backend spec from a string or table form.
// Tables appear both inline ({backend = "..."}) and as [[backends]]
// entries ({full = "...", platforms = [...]}).
func backendString(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case map[string]any:
		return backendFromMap(v)
	default:
		return ""
	}
}

// backendFromMap extracts the backend spec from a table-form entry,
// returning "" when the entry restricts itself to non-linux platforms.
func backendFromMap(v map[string]any) string {
	s, _ := v["backend"].(string)
	if s == "" {
		s, _ = v["full"].(string)
	}
	for _, key := range []string{"os", "platforms"} {
		if !platformListAllowsLinux(v[key]) {
			return ""
		}
	}
	return s
}

// platformListAllowsLinux reports whether a table's os/platforms list
// permits linux. An absent or empty list means no restriction.
func platformListAllowsLinux(raw any) bool {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return true
	}
	return slices.Contains(list, any("linux"))
}

// errUnsupported marks a backend/definition the compiler deliberately
// does not compile (unsupported kind or aqua package type). Distinct
// from hard errors: a YAML parse failure or unreadable file is format
// drift and must FAIL the build, not silently shrink the catalog.
var errUnsupported = errors.New("unsupported")

// coreBackendAqua translates mise's `core:` backends (its own built-in
// installers, unimplemented here) onto the aqua package that installs
// THE SAME TOOL. Registry translation, not curation.
//
// Two near-misses are deliberately absent, because "aqua has a package
// whose name matches" is not the test:
//
//   - python. mise means CPython; aqua's `astral-sh/uv` is a different
//     tool that happens to be this engine's pip backend and already has
//     its own catalog entry. Translating would hand a python request an
//     entry that installs uv.
//   - rust. aqua's `rust-lang/rustup` installs `rustup-init`, not a
//     toolchain, so the entry would land with no `cargo` on PATH — and
//     `cargo:` sources adopt `rust` expecting exactly that.
var coreBackendAqua = map[string]string{
	"bun":  "oven-sh/bun",
	"deno": "denoland/deno",
	"go":   "golang/go",
	"node": "nodejs/node",
	"zig":  "ziglang/zig",
}

// resolveBackend maps a mise backend spec onto an engine source. aqua
// backends must have a parseable, linux-supported definition in the
// aqua registry checkout; ecosystem backends pass through.
func resolveBackend(aquaDir, backend string) (string, *toolbelt.AquaPackage, error) {
	kind, ref, ok := strings.Cut(backend, ":")
	if !ok {
		return "", nil, errUnsupported
	}
	// Strip mise backend options ("ubi:owner/repo[exe=x]").
	if i := strings.IndexByte(ref, '['); i >= 0 {
		ref = ref[:i]
	}
	switch kind {
	case "aqua":
		return aquaSource(aquaDir, ref)
	case "core":
		// A core tool aqua does not package stays unavailable, reported
		// with its backend so the reason names what could not be read.
		aquaRef, ok := coreBackendAqua[ref]
		if !ok {
			return "", nil, errUnsupported
		}
		// backendSkip decides which aquaSource errors leave the tool
		// unavailable, exactly as for aqua:.
		return aquaSource(aquaDir, aquaRef)
	case "github":
		// mise's github backend (formerly ubi) installs a release asset,
		// which is what the release source does. The registry names the
		// repository and nothing else about the asset, so the choice is the
		// matcher's; see release.go.
		return toolbelt.SourceRelease + ":github/" + ref, nil, nil
	case "gitlab":
		return toolbelt.SourceRelease + ":gitlab/" + ref, nil, nil
	case "npm":
		return "npm:" + ref, nil, nil
	case "pipx":
		return "pip:" + ref, nil, nil
	case "cargo":
		return "cargo:" + ref, nil, nil
	case "go":
		return "go:" + ref, nil, nil
	default:
		// asdf:*, vfox:*, conda:*, gem:*, dotnet:*, spm:* are not
		// supported natively and are recorded as unavailable with their
		// backend as the reason.
		return "", nil, errUnsupported
	}
}

const (
	aquaTypeGoInstall = "go_install"
	aquaTypeHTTP      = "http"
	aquaTypeCargo     = "cargo"
)

// aquaArtifactTypes are the aqua package types the aqua: source installs
// from a downloaded artifact; aquaOtherTypes complete aqua's type enum
// (registry.json), so a type outside both is reported without its text.
var (
	aquaArtifactTypes = []string{"github_release", "http", "github_content", "github_archive"}
	aquaOtherTypes    = []string{
		aquaTypeCargo, "forgejo_release", "gitea_release", "gitlab_release", "go", "go_build", aquaTypeGoInstall,
	}
)

// aquaSource maps the aqua package at ref onto the engine source that
// installs it: aqua: with its definition for an artifact type, go: or
// cargo: for the go_install and cargo types, which name what those
// sources build.
func aquaSource(aquaDir, ref string) (string, *toolbelt.AquaPackage, error) {
	p, err := readAquaDef(aquaDir, ref)
	if err != nil {
		return "", nil, err
	}
	if p.Type == aquaTypeGoInstall || p.Type == aquaTypeCargo {
		source, buildErr := buildSource(&p)
		return source, nil, buildErr
	}
	aq, err := artifactDef(&p)
	if err != nil {
		return "", nil, err
	}
	return "aqua:" + ref, aq, nil
}

// buildSource translates a go_install or cargo package onto the go: or
// cargo: source. Those sources build one fixed path or crate at any
// version, so a definition whose root does not cover every version, or
// whose path is a template, stays unavailable.
func buildSource(p *toolbelt.AquaPackage) (string, error) {
	if c := strings.TrimSpace(p.VersionConstr); c != "" && c != "true" {
		return "", unsupportedType(p.Type, "its definition varies by version")
	}
	if p.Type == aquaTypeCargo {
		if p.Crate == "" {
			return "", unsupportedType(p.Type, "names no crate")
		}
		return toolbelt.SourceCargo + ":" + p.Crate, nil
	}
	// aqua's PackageInfo.GetPath: the repository's module path by default.
	path := cmp.Or(p.Path, "github.com/"+p.RepoOwner+"/"+p.RepoName)
	if strings.Contains(path, "{{") {
		return "", unsupportedType(p.Type, "its path varies by version")
	}
	if module.CheckImportPath(path) != nil {
		return "", unsupportedType(p.Type, "names no valid package path")
	}
	return toolbelt.SourceGo + ":" + path, nil
}

// loadAquaDef parses pkgs/<ref>/registry.yaml and keeps a definition of an
// artifact type, the only kind an aqua: entry can embed.
func loadAquaDef(aquaDir, ref string) (*toolbelt.AquaPackage, error) {
	p, err := readAquaDef(aquaDir, ref)
	if err != nil {
		return nil, err
	}
	return artifactDef(&p)
}

// artifactDef keeps p when the aqua: source installs its type and every
// variant verify checks, without the description, which travels on the
// catalog entry.
func artifactDef(p *toolbelt.AquaPackage) (*toolbelt.AquaPackage, error) {
	switch {
	case slices.Contains(aquaArtifactTypes, p.Type):
	case p.Type == "go_build":
		return nil, unsupportedType(p.Type, "needs a source build")
	default:
		return nil, unsupportedType(p.Type, "not supported")
	}
	if err := p.Verify(); err != nil {
		return nil, &verifyError{err}
	}
	p.Description = ""
	return p, nil
}

// readAquaDef parses the first package of pkgs/<ref>/registry.yaml. A
// failure is a fixed class: an overlay's ref is unvalidated, and the path
// or parser text quoting it is never printed.
func readAquaDef(aquaDir, ref string) (toolbelt.AquaPackage, error) {
	data, err := os.ReadFile(filepath.Join(aquaDir, filepath.FromSlash(ref), "registry.yaml"))
	if errors.Is(err, fs.ErrNotExist) {
		return toolbelt.AquaPackage{}, &defError{err, "aqua definition not found"}
	}
	if err != nil {
		return toolbelt.AquaPackage{}, &defError{err, "aqua definition unreadable"}
	}
	var doc struct {
		Packages []toolbelt.AquaPackage `yaml:"packages"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return toolbelt.AquaPackage{}, &defError{err, "aqua definition does not parse" + yamlLine(err)}
	}
	if len(doc.Packages) == 0 {
		return toolbelt.AquaPackage{}, errors.New("aqua definition has no packages")
	}
	if !addChecksum(ref, &doc.Packages[0]) {
		fmt.Fprintf(stderr, "toolcatalog: the checksum rule for %s fits no address of its definition any more\n", ref)
	}
	return doc.Packages[0], nil
}

// typeError is a real aqua package type the compiler does not install, a
// deliberate skip rather than drift. Its reason is what the unavailable
// entry shows.
type typeError struct{ reason string }

func (e *typeError) Error() string { return e.reason }
func (*typeError) Unwrap() error   { return errUnsupported }

func unsupportedType(typ, why string) error {
	name := "unknown aqua type"
	if slices.Contains(aquaArtifactTypes, typ) || slices.Contains(aquaOtherTypes, typ) {
		name = "aqua type " + typ
	}
	return &typeError{name + " (" + why + ")"}
}

// verifyError is an artifact definition AquaPackage.Verify refuses: the
// engine could not install it, so the tool is unavailable for that reason.
type verifyError struct{ err error }

func (e *verifyError) Error() string { return e.err.Error() }
func (*verifyError) Unwrap() error   { return errUnsupported }

// defError is an aqua definition failure printed as its fixed message, with
// the cause kept for errors.Is.
type defError struct {
	err error
	msg string
}

func (e *defError) Error() string { return e.msg }
func (e *defError) Unwrap() error { return e.err }

// tomlLine names the line of a TOML decode error, or "" when it has none.
func tomlLine(err error) string {
	if pe, ok := errors.AsType[toml.ParseError](err); ok && pe.Position.Line > 0 {
		return fmt.Sprintf(" at line %d", pe.Position.Line)
	}
	return ""
}

// yamlLine names the line of a YAML load error, or "" when the decoder
// reports none.
func yamlLine(err error) string {
	if le, ok := errors.AsType[*yaml.LoadError](err); ok && le.Mark.Line > 0 {
		return fmt.Sprintf(" at line %d", le.Mark.Line)
	}
	return ""
}

func firstLine(s string) string {
	first, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(first)
}
