package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/toolbelt/v3"
)

// writeAquaDef writes ref's registry.yaml under a fresh aqua directory.
func writeAquaDef(t *testing.T, ref, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, filepath.FromSlash(ref), "registry.yaml")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestResolveBackendCore pins which core: failures leave the tool unavailable
// and which fail the build: a missing or unevaluable package is a skip, while
// a registry file that does not parse is drift the build must report.
func TestResolveBackendCore(t *testing.T) {
	ref := coreBackendAqua["node"]
	if ref == "" {
		t.Fatal(`coreBackendAqua has no "node" entry; pick another core tool for this test`)
	}
	for _, tc := range []struct {
		name, body string
		wantSkip   bool
	}{
		{name: "missing package", wantSkip: true},
		{name: "unevaluable type", body: "packages:\n  - type: go_install\n", wantSkip: true},
		{name: "syntax error", body: "packages: [\n", wantSkip: false},
		{name: "wrong type", body: "packages: notalist\n", wantSkip: false},
		{name: "no packages", body: "packages: []\n", wantSkip: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.body != "" {
				dir = writeAquaDef(t, ref, tc.body)
			}
			_, _, err := resolveBackend(dir, "core:node")
			if err == nil {
				t.Fatal("resolveBackend(core:node) = nil error, want one")
			}
			if skip, _ := backendSkip("core:node", err); skip != tc.wantSkip {
				t.Errorf("resolveBackend(core:node) = %v, backendSkip = %v, want %v", err, skip, tc.wantSkip)
			}
		})
	}
}

// TestReadRequirements_IgnoresOneLeadingBOM pins that a requirements file
// saved with a byte-order mark keeps its first line a comment or a plain name,
// and that only one leading mark is dropped.
func TestReadRequirements_IgnoresOneLeadingBOM(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want []string
	}{
		"before a comment":                       {"\ufeff# tools\njq\n", []string{"jq"}},
		"before a name":                          {"\ufeffjq\nuv\n", []string{"jq", "uv"}},
		"a second mark stays on the name":        {"\ufeff\ufeffjq\n", []string{"\ufeffjq"}},
		"a mark after a space stays on the name": {" \ufeffjq\n", []string{"\ufeffjq"}},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "requirements.txt")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			got := readRequirements(path)
			if !slices.Equal(got, tc.want) {
				t.Errorf("readRequirements = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestParseRefs pins the name=<tag>@<commit> form, the split at the last "@",
// and that a malformed or repeated pair is refused rather than dropped.
func TestParseRefs(t *testing.T) {
	refs, commits, err := parseRefs("mise=v2026.1.0@abc123, aqua=v4@x@def456")
	wantRefs := map[string]string{"mise": "v2026.1.0", "aqua": "v4@x"}
	wantCommits := map[string]string{"mise": "abc123", "aqua": "def456"}
	if err != nil || !maps.Equal(refs, wantRefs) || !maps.Equal(commits, wantCommits) {
		t.Errorf("parseRefs = %v, %v, %v, want %v, %v", refs, commits, err, wantRefs, wantCommits)
	}
	if refs, commits, err := parseRefs(""); err != nil || len(refs) != 0 || len(commits) != 0 {
		t.Errorf("parseRefs(\"\") = %v, %v, %v, want no refs", refs, commits, err)
	}
	for _, bad := range []string{"mise=v1", "mise=@abc", "mise=v1@", "=v1@abc", "mise", "mise=v1@abcd,", "mise=v1@abcd,mise=v2@beef", "mise=v1@HEAD", "mise=v1@abc", "mise =v1@abcd", "mise=v1 @abcd", "mise=v 1@abcd"} {
		if _, _, err := parseRefs(bad); err == nil {
			t.Errorf("parseRefs(%q) = nil error, want a refusal", bad)
		}
	}
	t.Run("compile exits on a malformed pair", func(t *testing.T) {
		_, stderr, code := runMain(t, "-mise", t.TempDir(), "-aqua", t.TempDir(), "-refs", "mise=v1")
		wantCode(t, code, 1)
		if !strings.Contains(stderr, "pair 1 is not name=<tag>@<commit>") {
			t.Errorf("stderr = %q, want the -refs refusal", stderr)
		}
	})
}

// TestHelperMain is not a test: runMain re-runs the test binary with only
// this test selected and the command's arguments after "--", so a log.Fatal
// or os.Exit is observable. A plain run has no arguments there and returns.
func TestHelperMain(t *testing.T) {
	args := flag.Args()
	if len(args) == 0 {
		return
	}
	os.Args = append([]string{"toolcatalog"}, args...)
	main()
	os.Exit(0)
}

// runMain runs the command in a child process and returns what it wrote and
// its exit code.
func runMain(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"-test.run=^TestHelperMain$", "--"}, args...)...)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatalf("run the command: %v", err)
	}
	return out.String(), errOut.String(), code
}

// writeFile writes body at dir/rel, creating its parents.
func writeFile(t *testing.T, dir, rel, body string) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// registries lays out empty mise and aqua checkouts with their LICENSE files.
func registries(t *testing.T) (root, miseDir, aquaDir string) {
	t.Helper()
	root = t.TempDir()
	writeFile(t, root, "mise/LICENSE", "MIT")
	writeFile(t, root, "aqua/LICENSE", "MIT")
	miseDir, aquaDir = filepath.Join(root, "mise", "registry"), filepath.Join(root, "aqua", "pkgs")
	for _, d := range []string{miseDir, aquaDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root, miseDir, aquaDir
}

const (
	esc    = "\x1b"
	marker = "MARKER"
)

// TestTerminalOutputCarriesNoControlByteOrResolverCause pins that compile
// and verify print every line through one cleaning writer, and print an aqua definition failure as its fixed class, never the
// unvalidated ref, path or decoder text behind it.
func TestTerminalOutputCarriesNoControlByteOrResolverCause(t *testing.T) {
	clean := func(t *testing.T, stdout, stderr string, absent ...string) {
		t.Helper()
		for _, s := range absent {
			if strings.Contains(stdout, s) || strings.Contains(stderr, s) {
				t.Errorf("output carries %q:\nstdout: %q\nstderr: %q", s, stdout, stderr)
			}
		}
		if strings.ContainsFunc(stdout+stderr, unsafeOnTerminal) {
			t.Errorf("output carries a control or bidi rune:\nstdout: %q\nstderr: %q", stdout, stderr)
		}
	}
	for name, args := range map[string][]string{
		"compile unknown flag": {"-x" + esc + "[2J"},
		"verify unknown flag":  {"verify", "-x" + esc + "[2J"},
		"bidi in a flag":       {"-x\u202egnp.exe"},
		"missing argument":     {"-refs"},
		"URL as a flag":        {"---https://h.invalid/" + marker},
		"URL as a verify flag": {"verify", "-https://h.invalid/" + marker + "=1"},
	} {
		t.Run(name, func(t *testing.T) {
			stdout, stderr, code := runMain(t, args...)
			clean(t, stdout, stderr, marker, "h.invalid")
			if code != 2 {
				t.Errorf("exit code = %d, want 2", code)
			}
			if !strings.Contains(stderr, "toolcatalog: invalid flag or missing flag argument") {
				t.Errorf("stderr = %q, want the fixed parse error", stderr)
			}
			if !strings.Contains(stderr, "Usage of") {
				t.Errorf("stderr = %q, want the usage", stderr)
			}
		})
	}
	t.Run("verify read failure names no absolute path", func(t *testing.T) {
		dir := t.TempDir()
		req := writeFile(t, dir, "req.txt", "jq\n")
		stdout, stderr, code := runMain(t, "verify", "-catalog", filepath.Join(dir, "cat"+esc+"[2J\u202e.json"), "-require", req)
		clean(t, stdout, stderr, dir)
		wantCode(t, code, 1)
		if !strings.Contains(stderr, "read catalog cat [2J .json: no such file or directory") {
			t.Errorf("stderr = %q, want the read failure naming the file and its reason", stderr)
		}
	})
	t.Run("verify keeps catalog reason prose sanitized", func(t *testing.T) {
		dir := t.TempDir()
		cat := writeFile(t, dir, "cat.json", `{"entries":{"jq":{"name":"jq","source":"npm:jq"}},`+
			`"unavailable":{"widget":{"name":"widget","reason":"MARKER\u001b[2J\nsecond line"}}}`)
		req := writeFile(t, dir, "req.txt", "widget\nwid"+esc+"get\n")
		stdout, stderr, code := runMain(t, "verify", "-catalog", cat, "-require", req)
		clean(t, stdout, stderr, "\nsecond line")
		wantCode(t, code, 1)
		if !strings.Contains(stderr, marker) {
			t.Errorf("stderr = %q, want the reason prose kept", stderr)
		}
	})
	t.Run("verify success names the catalog by its base name", func(t *testing.T) {
		dir := t.TempDir()
		cat := writeFile(t, dir, "cat"+esc+"[2J.json", `{"entries":{"jq":{"name":"jq","source":"npm:jq"}}}`)
		req := writeFile(t, dir, "req.txt", "jq\n")
		stdout, stderr, code := runMain(t, "verify", "-catalog", cat, "-require", req)
		clean(t, stdout, stderr, dir)
		wantCode(t, code, 0)
		if !strings.Contains(stdout, "1 required tools resolve in cat [2J.json, which has 1 entries") {
			t.Errorf("stdout = %q, want the success line naming the catalog file", stdout)
		}
	})
	t.Run("compile overlay read failure names the overlay by its base name", func(t *testing.T) {
		root, miseDir, aquaDir := registries(t)
		stdout, stderr, code := runMain(t, "-mise", miseDir, "-aqua", aquaDir,
			"-overlay", filepath.Join(root, "ov"+esc+"[2J.json"), "-out", filepath.Join(root, "out.json"))
		clean(t, stdout, stderr, root)
		wantCode(t, code, 1)
		if !strings.Contains(stderr, "toolcatalog: overlay ov [2J.json: no such file or directory") {
			t.Errorf("stderr = %q, want the overlay's file name and the reason", stderr)
		}
	})
	t.Run("compile overlay of the filesystem root names no path", func(t *testing.T) {
		root, miseDir, aquaDir := registries(t)
		stdout, stderr, code := runMain(t, "-mise", miseDir, "-aqua", aquaDir, "-overlay", "/", "-out", filepath.Join(root, "out.json"))
		clean(t, stdout, stderr, root)
		wantCode(t, code, 1)
		if !strings.Contains(stderr, "toolcatalog: overlay the filesystem root: is a directory") {
			t.Errorf("stderr = %q, want the root named by its role", stderr)
		}
	})
	for name, def := range map[string]string{
		"missing definition":             "",
		"definition with no packages":    "packages: []\n",
		"definition that does not parse": "packages: [" + marker + "\n",
		"definition of the wrong shape":  "packages: " + marker + "\n",
	} {
		t.Run("compile overlay resolver "+name, func(t *testing.T) {
			root, miseDir, aquaDir := registries(t)
			if def != "" {
				writeFile(t, aquaDir, "owner/"+marker+"/registry.yaml", def)
			}
			ov := writeFile(t, root, "ov.json", `{"entries":{"x":{"source":"aqua:owner/`+marker+`"}}}`)
			stdout, stderr, code := runMain(t, "-mise", miseDir, "-aqua", aquaDir, "-overlay", ov,
				"-out", filepath.Join(root, "out.json"))
			clean(t, stdout, stderr, marker)
			wantCode(t, code, 1)
			if !strings.Contains(stderr, "aqua definition") {
				t.Errorf("stderr = %q, want the definition failure class", stderr)
			}
		})
	}
	t.Run("compile drift names a sanitized registry entry", func(t *testing.T) {
		root, miseDir, aquaDir := registries(t)
		writeFile(t, miseDir, "to"+esc+"[2Jol.toml", `backends = ["aqua:owner/repo"]`+"\n")
		writeFile(t, aquaDir, "owner/repo/registry.yaml", "packages: []\n")
		stdout, stderr, code := runMain(t, "-mise", miseDir, "-aqua", aquaDir, "-out", filepath.Join(root, "out.json"))
		clean(t, stdout, stderr)
		wantCode(t, code, 1)
		if !strings.Contains(stderr, "aqua definition has no packages") {
			t.Errorf("stderr = %q, want the drift failure", stderr)
		}
	})
	t.Run("compile success names the output by its base name", func(t *testing.T) {
		root, miseDir, aquaDir := registries(t)
		for i := range 400 {
			writeFile(t, miseDir, fmt.Sprintf("tool%d.toml", i), fmt.Sprintf("backends = [\"npm:tool%d\"]\n", i))
		}
		for i := range 50 {
			writeFile(t, miseDir, fmt.Sprintf("gone%d.toml", i), "backends = [\"asdf:gone\"]\n")
		}
		out := filepath.Join(root, "out"+esc+"[2J.json")
		stdout, stderr, code := runMain(t, "-mise", miseDir, "-aqua", aquaDir, "-out", out)
		clean(t, stdout, stderr, root)
		wantCode(t, code, 0)
		if !strings.Contains(stdout, "toolcatalog: 400 tools, 0 of them aqua-backed, 50 unavailable, 0 non-linux, written to out [2J.json") {
			t.Errorf("stdout = %q, want the summary naming the output file", stdout)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("compiled catalog not written: %v\nstderr: %q", err, stderr)
		}
		var c toolbelt.Catalog
		if err := json.Unmarshal(data, &c); err != nil || len(c.Entries) != 400 || len(c.Unavailable) != 50 {
			t.Errorf("compiled catalog = %d entries, %d unavailable, err %v; want 400, 50, nil",
				len(c.Entries), len(c.Unavailable), err)
		}
	})
}

func wantCode(t *testing.T, got, want int) {
	t.Helper()
	if got != want {
		t.Errorf("exit code = %d, want %d", got, want)
	}
}

// unsafeOnTerminal is every rune the cleaning writer replaces.
func unsafeOnTerminal(r rune) bool {
	return r != '\n' && r != '\t' && textsafe.IsUnsafeSingleLine(r)
}

// TestCatalogInvariantsOmitTheSource pins that an unavailable entry carrying
// a source is reported by name only, since an overlay source can hold a URL.
func TestCatalogInvariantsOmitTheSource(t *testing.T) {
	c := &toolbelt.Catalog{
		Entries:     map[string]toolbelt.CatalogEntry{},
		Unavailable: map[string]toolbelt.CatalogEntry{},
		Backends:    toolbelt.DefaultBackends(),
	}
	for i := range 400 {
		c.Entries[fmt.Sprintf("tool%d", i)] = toolbelt.CatalogEntry{Source: "npm:tool"}
	}
	for i := range 50 {
		c.Unavailable[fmt.Sprintf("gone%d", i)] = toolbelt.CatalogEntry{Reason: "asdf:gone"}
	}
	c.Unavailable["gone0"] = toolbelt.CatalogEntry{Reason: "asdf:gone", Source: "npm:https://u:" + marker + "@host/x"}
	err := catalogInvariants(c)
	if err == nil || strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), "unavailable.gone0.source: an unavailable entry carries no source") {
		t.Errorf("catalogInvariants = %v, want the name without the source", err)
	}
}

// TestToolcatalogNeverPrintsTheBackendString pins that a reason or drift
// failure names an allowlisted backend kind and a plain ref, never the
// registry's backend text, whose options or ref can carry a URL.
func TestToolcatalogNeverPrintsTheBackendString(t *testing.T) {
	for _, tc := range []struct{ backend, want string }{
		{"aqua:o/r[url=https://h.invalid/" + marker + "]", "aqua:o/r"},
		{"vfox:https://h.invalid/" + marker, "vfox backend with an unprintable ref"},
		{"aqua:/" + marker + "/x", "aqua backend with an unprintable ref"},
		{"aqua:owner/../" + marker, "aqua backend with an unprintable ref"},
		{"https://h.invalid/" + marker + ":x", "unsupported backend"},
		{"asdf:gone", "asdf:gone"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			if got := backendLabel(tc.backend); got != tc.want {
				t.Errorf("backendLabel(%q) = %q, want %q", tc.backend, got, tc.want)
			}
		})
	}
	t.Run("unavailable reason", func(t *testing.T) {
		_, miseDir, aquaDir := registries(t)
		writeFile(t, miseDir, "x.toml", `backends = ["vfox:https://h.invalid/`+marker+`"]`+"\n")
		_, oc, err := compileEntry(miseDir, aquaDir, "x")
		if err != nil || oc.kind != outcomeUnavailable || strings.Contains(oc.reason, marker) {
			t.Errorf("compileEntry = %+v, %v; want unavailable with no backend text", oc, err)
		}
	})
	t.Run("drift failure", func(t *testing.T) {
		root, miseDir, aquaDir := registries(t)
		writeFile(t, miseDir, "x.toml", `backends = ["aqua:o/r[url=https://h.invalid/`+marker+`]"]`+"\n")
		writeFile(t, aquaDir, "o/r/registry.yaml", "packages: []\n")
		_, stderr, code := runMain(t, "-mise", miseDir, "-aqua", aquaDir, "-out", filepath.Join(root, "out.json"))
		wantCode(t, code, 1)
		if strings.Contains(stderr, marker) || !strings.Contains(stderr, "backend aqua:o/r: aqua definition has no packages") {
			t.Errorf("stderr = %q, want the backend label without its options", stderr)
		}
	})
	t.Run("registry file that does not parse", func(t *testing.T) {
		root, miseDir, aquaDir := registries(t)
		writeFile(t, miseDir, "x.toml", "backends = [\"https://h.invalid/"+marker+"\n")
		_, stderr, code := runMain(t, "-mise", miseDir, "-aqua", aquaDir, "-out", filepath.Join(root, "out.json"))
		wantCode(t, code, 1)
		if strings.Contains(stderr, marker) || !strings.Contains(stderr, "mise registry file does not parse") {
			t.Errorf("stderr = %q, want the fixed parse class", stderr)
		}
	})
}

// TestLoadAquaDef_KeepsTheChecksumFileFormat: a registry checksum's
// file_format and pattern reach the compiled definition.
func TestLoadAquaDef_KeepsTheChecksumFileFormat(t *testing.T) {
	dir := writeAquaDef(t, "x-motemen/ghq", `packages:
  - type: github_release
    repo_owner: x-motemen
    repo_name: ghq
    asset: ghq_{{.OS}}_{{.Arch}}.zip
    checksum:
      type: github_release
      asset: SHASUMS
      file_format: regexp
      algorithm: sha1
      pattern:
        checksum: ^(\b[A-Fa-f0-9]{40}\b)
        file: "^\\b[A-Fa-f0-9]{40}\\b\\s+(\\S+)$"
`)
	p, err := loadAquaDef(dir, "x-motemen/ghq")
	if err != nil {
		t.Fatal(err)
	}
	want := toolbelt.AquaChecksumPattern{Checksum: `^(\b[A-Fa-f0-9]{40}\b)`, File: `^\b[A-Fa-f0-9]{40}\b\s+(\S+)$`}
	if c := p.Checksum; c == nil || c.FileFormat != "regexp" || c.Pattern == nil || *c.Pattern != want {
		t.Errorf("checksum = %+v, want file_format regexp and pattern %+v", c, want)
	}
}

// TestLoadAquaDef_KeepsTheVersionErrorMessage: a version override's
// error_message reaches the compiled definition.
func TestLoadAquaDef_KeepsTheVersionErrorMessage(t *testing.T) {
	dir := writeAquaDef(t, "sharkdp/fd", `packages:
  - type: github_release
    repo_owner: sharkdp
    repo_name: fd
    asset: fd-{{.Version}}.tar.gz
    version_constraint: "false"
    version_overrides:
      - version_constraint: semver("<= 3.1.0")
        error_message: The version is too old. Please upgrade to a newer version.
      - version_constraint: "true"
`)
	p, err := loadAquaDef(dir, "sharkdp/fd")
	if err != nil {
		t.Fatal(err)
	}
	const want = "The version is too old. Please upgrade to a newer version."
	if len(p.VersionOverrides) != 2 || p.VersionOverrides[0].ErrorMessage == nil || *p.VersionOverrides[0].ErrorMessage != want {
		t.Errorf("version_overrides = %+v, want one carrying error_message %q", p.VersionOverrides, want)
	}
}

func TestLoadAquaDef_KeepsThePackageName(t *testing.T) {
	dir := writeAquaDef(t, "cloudflare/cfssl/cfssljson", `packages:
  - type: github_release
    name: cloudflare/cfssl/cfssljson
    repo_owner: cloudflare
    repo_name: cfssl
    asset: cfssljson_{{trimV .Version}}_{{.OS}}_{{.Arch}}
`)
	p, err := loadAquaDef(dir, "cloudflare/cfssl/cfssljson")
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "cloudflare/cfssl/cfssljson" {
		t.Errorf("name = %q, want cloudflare/cfssl/cfssljson", p.Name)
	}
}

// TestResolveBackend_AquaPackageTypes: go_install and cargo packages become
// the go: and cargo: sources that build them, a github_archive package stays
// an aqua: entry with its definition, and any other type is unavailable with
// a reason naming the type.
func TestResolveBackend_AquaPackageTypes(t *testing.T) {
	for _, tc := range []struct {
		name, body, wantSource, wantReason string
		wantDef                            bool
	}{
		{
			name:       "go_install path",
			body:       "  - type: go_install\n    repo_owner: o\n    repo_name: r\n    path: golang.org/x/tools/cmd/stringer\n",
			wantSource: "go:golang.org/x/tools/cmd/stringer",
		},
		{
			name:       "go_install defaults to the repository path",
			body:       "  - type: go_install\n    repo_owner: o\n    repo_name: r\n",
			wantSource: "go:github.com/o/r",
		},
		{
			name:       "cargo crate",
			body:       "  - name: crates.io/gitu\n    type: cargo\n    repo_owner: altsem\n    repo_name: gitu\n    crate: gitu\n",
			wantSource: "cargo:gitu",
		},
		{
			name:       "github_archive",
			body:       "  - type: github_archive\n    repo_owner: o\n    repo_name: r\n",
			wantSource: "aqua:o/r",
			wantDef:    true,
		},
		{
			name: "go_install path by version range",
			body: "  - type: go_install\n    repo_owner: o\n    repo_name: r\n    version_constraint: \"false\"\n" +
				"    version_overrides:\n      - version_constraint: \"true\"\n        path: github.com/o/r/cmd/r\n",
			wantReason: "aqua type go_install (its definition varies by version)",
		},
		{
			name:       "go_install templated path",
			body:       "  - type: go_install\n    repo_owner: o\n    repo_name: r\n    path: github.com/o/r/v{{.Version}}\n",
			wantReason: "aqua type go_install (its path varies by version)",
		},
		{
			name:       "go_install without a path",
			body:       "  - type: go_install\n",
			wantReason: "aqua type go_install (names no valid package path)",
		},
		{
			name:       "cargo without a crate",
			body:       "  - type: cargo\n    repo_owner: o\n    repo_name: r\n",
			wantReason: "aqua type cargo (names no crate)",
		},
		{
			name:       "go_build",
			body:       "  - type: go_build\n    repo_owner: o\n    repo_name: r\n",
			wantReason: "aqua type go_build (needs a source build)",
		},
		{
			name:       "another aqua type",
			body:       "  - type: gitlab_release\n    repo_owner: o\n    repo_name: r\n",
			wantReason: "aqua type gitlab_release (not supported)",
		},
		{
			name:       "an unknown type",
			body:       "  - type: \"evil\\e[31m\"\n    repo_owner: o\n    repo_name: r\n",
			wantReason: "unknown aqua type (not supported)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeAquaDef(t, "o/r", "packages:\n"+tc.body)
			source, aq, err := resolveBackend(dir, "aqua:o/r")
			if tc.wantReason != "" {
				skip, reason := backendSkip("aqua:o/r", err)
				if !skip || reason != tc.wantReason {
					t.Errorf("resolveBackend = %v, backendSkip = %v %q, want a skip with %q", err, skip, reason, tc.wantReason)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveBackend = %v", err)
			}
			if source != tc.wantSource || (aq != nil) != tc.wantDef {
				t.Errorf("resolveBackend = %q, definition %v, want %q, definition %v", source, aq != nil, tc.wantSource, tc.wantDef)
			}
		})
	}
}

// TestResolveBackend_RefusesADefinitionTheEngineCannotInstall: an artifact
// definition the engine cannot install on linux leaves the tool unavailable
// with the reason, and an overlay naming it fails; one that installs on one
// arch only still compiles.
func TestResolveBackend_RefusesADefinitionTheEngineCannotInstall(t *testing.T) {
	for _, tc := range []struct {
		name, body, wantReason string
	}{
		{
			name: "an unsupported checksum algorithm",
			body: "  - type: github_release\n    repo_owner: o\n    repo_name: r\n    asset: r.tar.gz\n" +
				"    checksum:\n      type: github_release\n      asset: sums\n      algorithm: crc32\n",
			wantReason: "aqua:o/r: checksum.algorithm is not supported (root on linux/amd64)",
		},
		{
			name:       "no linux variant",
			body:       "  - type: github_release\n    repo_owner: o\n    repo_name: r\n    asset: r.zip\n    supported_envs: [darwin]\n",
			wantReason: "aqua:o/r: no version installs on linux",
		},
		{
			name: "amd64 only",
			body: "  - type: github_release\n    repo_owner: o\n    repo_name: r\n    asset: r.tar.gz\n    supported_envs: [linux/amd64]\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeAquaDef(t, "o/r", "packages:\n"+tc.body)
			source, _, err := resolveBackend(dir, "aqua:o/r")
			_, loadErr := loadAquaDef(dir, "o/r")
			if tc.wantReason == "" {
				if err != nil || source != "aqua:o/r" || loadErr != nil {
					t.Errorf("resolveBackend = %q, %v; loadAquaDef = %v; want aqua:o/r", source, err, loadErr)
				}
				return
			}
			if skip, reason := backendSkip("aqua:o/r", err); !skip || reason != tc.wantReason {
				t.Errorf("resolveBackend = %v, backendSkip = %v %q, want a skip with %q", err, skip, reason, tc.wantReason)
			}
			if loadErr == nil {
				t.Error("loadAquaDef = nil error, want the overlay refused")
			}
		})
	}
}

// TestVerifyRefusesCommandsInTheCatalogOnly pins that verify refuses a
// published catalog carrying a command, while an -overlay may carry one.
func TestVerifyRefusesCommandsInTheCatalogOnly(t *testing.T) {
	dir := t.TempDir()
	req := writeFile(t, dir, "req.txt", "jq\n")
	t.Run("catalog", func(t *testing.T) {
		cat := writeFile(t, dir, "scripted.json", `{"entries":{"jq":{"name":"jq","source":"npm:jq","install":"true"}}}`)
		_, stderr, code := runMain(t, "verify", "-catalog", cat, "-require", req)
		wantCode(t, code, 1)
		if !strings.Contains(stderr, "entries.jq.install") {
			t.Errorf("stderr = %q, want the entry and field named", stderr)
		}
	})
	t.Run("overlay", func(t *testing.T) {
		cat := writeFile(t, dir, "plain.json", `{"entries":{"jq":{"name":"jq","source":"npm:jq"}}}`)
		ov := writeFile(t, dir, "ov.json", `{"entries":{"jq":{"name":"jq","source":"manual","install":"true"}}}`)
		stdout, stderr, code := runMain(t, "verify", "-catalog", cat, "-require", req, "-overlay", ov)
		wantCode(t, code, 0)
		if !strings.Contains(stdout, "1 required tools resolve") {
			t.Errorf("stdout = %q, stderr = %q, want the success line", stdout, stderr)
		}
	})
}

// TestCatalogInvariantsRefuseANameInBothMaps pins that the compiler still
// refuses a catalog that offers one tool as installable and unavailable.
func TestCatalogInvariantsRefuseANameInBothMaps(t *testing.T) {
	c := &toolbelt.Catalog{
		Entries:     map[string]toolbelt.CatalogEntry{"jq": {Name: "jq", Source: "npm:jq"}},
		Unavailable: map[string]toolbelt.CatalogEntry{"jq": {Name: "jq", Reason: "core:jq"}},
		Backends:    toolbelt.DefaultBackends(),
	}
	if err := catalogInvariants(c); err == nil || !strings.Contains(err.Error(), "unavailable.jq: the name is also in entries") {
		t.Errorf("catalogInvariants = %v, want the overlap refused", err)
	}
}

// TestVerifyJudgesTheCatalogBeforeOverlays pins that verify refuses a
// published catalog the engine would refuse, even when an overlay would
// repair it: the engine loads the document before any overlay.
func TestVerifyJudgesTheCatalogBeforeOverlays(t *testing.T) {
	dir := t.TempDir()
	req := writeFile(t, dir, "req.txt", "jq\n")
	cat := writeFile(t, dir, "both.json", `{"entries":{"jq":{"name":"jq","source":"npm:jq"}},"unavailable":{"jq":{"name":"jq","reason":"core:jq"}}}`)
	ov := writeFile(t, dir, "ov.json", `{"entries":{"jq":{"name":"jq","source":"npm:jq"}}}`)
	_, stderr, code := runMain(t, "verify", "-catalog", cat, "-require", req, "-overlay", ov)
	wantCode(t, code, 1)
	if !strings.Contains(stderr, "unavailable.jq: the name is also in entries") {
		t.Errorf("stderr = %q, want the overlap named", stderr)
	}
}
