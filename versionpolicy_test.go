package toolbelt

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidVersion(t *testing.T) {
	cases := []struct {
		desc    string
		source  string
		version string
		want    bool
	}{
		// The reported failure: Debian spells openssh-client's version
		// with an epoch, and the engine refused to add it.
		{"apt epoch", "apt:openssh-client", "1:10.0p1-7+deb13u4", true},
		{"apt no epoch", "apt:nano", "8.4-1+deb13u1", true},
		{"apt tilde prerelease", "apt:foo", "1.2~rc1-1", true},
		{"apt multi-digit epoch", "apt:foo", "12:1.0-1", true},
		{"apt colon without an epoch", "apt:foo", "1.0:2-1", false},
		{"apt shell metacharacter", "apt:foo", "1.0; rm -rf /", false},

		// A forge's tag reaches a path only through versionDirName, so it may
		// have a slash; a registry's version has none.
		{"aqua tag", "aqua:cli/cli", "v2.96.0", true},
		{"release tag with a plus", "release:github/adoptium/temurin21-binaries", "jdk-21.0.5+11", true},
		{"go pseudo-version", "go:golang.org/x/tools/gopls", "v0.0.0-20260101120000-abcdef123456", true},
		{"npm prerelease", "npm:pyright", "1.0.0-beta.1", true},
		{"tag rejects an epoch", "aqua:cli/cli", "1:2.0", false},
		{"tag rejects a tilde", "aqua:cli/cli", "1.2~rc1", false},
		{"tag rejects a path separator", "aqua:cli/cli", "v1/../../etc", false},
		{"tag rejects dot-dot", "aqua:cli/cli", "..", false},
		{"tag rejects a leading dash", "aqua:cli/cli", "-rf", false},
		{"an aqua tag carries a package path", "aqua:kubernetes-sigs/kustomize", "kustomize/v5.8.3", true},
		{"an aqua tag carries a scope", "aqua:biomejs/biome", "@biomejs/biome@2.6.10", true},
		{"an aqua tag rejects an empty segment", "aqua:o/r", "a//b", false},
		{"an aqua tag rejects a dot segment", "aqua:o/r", "a/./b", false},
		{"an aqua tag rejects a trailing slash", "aqua:o/r", "a/", false},
		{"a release tag carries a path", "release:github/unisonweb/unison", "release/2.0.2", true},
		{"a release tag rejects dot-dot", "release:github/o/r", "release/../2.0.2", false},
		{"a release tag rejects a leading dash", "release:github/o/r", "-rf", false},
		{"a registry version rejects a slash", "npm:x", "release/2.0.2", false},
		{"manual tag", SourceManual, "2025-01-06", true},
		{"manual rejects a substitution", SourceManual, "$(evil)", false},

		// PyPI publishes an epoch too, with a different separator.
		{"pip epoch", "pip:ruff", "1!2.0.post1", true},
		{"pip underscore", "pip:ruff", "1.0_1", true},
		{"pip rejects a colon", "pip:ruff", "1:2.0", false},

		// A source-less row is inert, so the union applies.
		{"no source takes the union", "", "1:10.0p1-7+deb13u4", true},
		{"no source still refuses a space", "", "a b", false},

		{"empty version", "aqua:cli/cli", "", false},
		{"at the length cap", "aqua:cli/cli", strings.Repeat("a", maxVersionLen), true},
		{"over the length cap", "aqua:cli/cli", strings.Repeat("a", maxVersionLen+1), false},
		{"over the cap under Debian too", "apt:foo", strings.Repeat("1", maxVersionLen+1), false},
	}
	for _, c := range cases {
		t.Run(c.desc, func(t *testing.T) {
			if got := validVersion(c.source, c.version); got != c.want {
				t.Errorf("validVersion(%q, %q) = %v, want %v", c.source, c.version, got, c.want)
			}
		})
	}
}

// TestVersionRejectedNamesTheGrammar pins the diagnostic, because the
// message is the whole reason the policy is per-source: "contains illegal
// characters" sent a reader looking for a typo in a version Debian had
// spelled correctly.
func TestVersionRejectedNamesTheGrammar(t *testing.T) {
	cases := []struct{ source, want string }{
		{"apt:openssh-client", "Debian version"},
		{"pip:ruff", "PEP 440"},
		{"aqua:cli/cli", "release tag"},
		{"", "legal version string"},
	}
	for _, c := range cases {
		err := versionRejected(c.source)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("versionRejected(%q) = %v, want it to name %q", c.source, err, c.want)
		}
	}
}

// TestRefusedVersionAndPythonOmitTheValue keeps a credential typed into a
// version or python field out of the refusal, which reaches job output.
func TestRefusedVersionAndPythonOmitTheValue(t *testing.T) {
	const secret = "ghp_notARealToken123/x"
	cases := map[string]struct {
		tool Tool
		want string
	}{
		"version":            {tool: Tool{Source: "aqua:cli/cli", Version: secret + "!"}, want: "release tag"},
		"python":             {tool: Tool{Source: "pip:ruff", Python: secret}, want: "python is not a version"},
		"python on a source": {tool: Tool{Source: "npm:pyright", Python: secret}, want: "python is not a version"},
		"source":             {tool: Tool{Source: secret, Python: "3.14"}, want: "source must be <kind>:<ref> or manual"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := validateTool(&tc.tool)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validateTool = %v, want it to name %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "ghp_") {
				t.Errorf("validateTool = %v, must not contain the refused value", err)
			}
		})
	}
}

// TestRefusedSourceTextIsNotEchoed pins that a source ref which failed its
// grammar is named by the grammar it broke, never quoted.
func TestRefusedSourceTextIsNotEchoed(t *testing.T) {
	const secret = "ghp_notARealToken123"
	ctx := context.Background()
	v := newTestVersionResolver(http.DefaultClient)
	in := &installer{}
	deep := secret + strings.Repeat("/x", maxGoModulePrefixes)
	cases := map[string]struct {
		err  error
		want string
	}{
		"apt source":       {err: validateSource("apt:"+secret+"=1", ""), want: "valid Debian package name"},
		"unknown kind":     {err: validateSource(secret+":x", ""), want: "source kind must be one of"},
		"release shape":    {err: validateSource("release:github/"+secret+"/r/x", ""), want: "release:github/<owner>/<repo>"},
		"release host":     {err: validateSource("release:"+secret+"/o/r", ""), want: "unknown release host"},
		"release owner":    {err: validateSource("release:github//"+secret, ""), want: "release:github/<owner>/<repo>"},
		"install kind":     {err: installErr(in.install(ctx, "widget", &Tool{Source: secret + ":x"}, nil, &ToolStatus{})), want: "unknown source kind"},
		"version source":   {err: resolveErr(v.Latest(ctx, &Tool{Source: secret + ":x"}, nil)), want: "no version source"},
		"aqua ref":         {err: resolveErr(v.Latest(ctx, &Tool{Source: "aqua:" + secret}, nil)), want: "aqua ref must be owner/repo"},
		"go path elements": {err: resolveErr(v.latestGoModule(ctx, deep, false)), want: "elements, more than"},
		"go path grammar":  {err: resolveErr(v.latestGoModule(ctx, secret+"/a b", false)), want: "invalid go package path"},
		"apt hold":         {err: in.syncAptHold(ctx, secret+"=1", true), want: "not a valid package name"},
		"apt index name":   {err: (*aptIndex)(nil).knownName(ctx, secret+"=1"), want: "invalid package name"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if tc.err == nil || !strings.Contains(tc.err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to name %q", tc.err, tc.want)
			}
			if strings.Contains(tc.err.Error(), secret) {
				t.Errorf("error = %v, must not contain the refused source text", tc.err)
			}
		})
	}
}

// TestAddNamesTheToolOnARefusedSource pins that Add's source refusal carries
// the tool name, since the refused text itself is omitted.
func TestAddNamesTheToolOnARefusedSource(t *testing.T) {
	e := newTestEngine(t, nil)
	_, err := e.Add(context.Background(), &AddRequest{Name: "widget", Source: "ghp_notARealToken123:x"})
	if err == nil || !strings.HasPrefix(err.Error(), "widget: ") {
		t.Fatalf("Add = %v, want it prefixed with the tool name", err)
	}
	if strings.Contains(err.Error(), "ghp_") {
		t.Errorf("Add = %v, must not contain the refused source text", err)
	}
}

func installErr(_ installOutcome, err error) error { return err }

func resolveErr(_ string, err error) error { return err }

// TestSourceVersionGrammarIsTotal fails when a Source* constant is added
// without deciding its version alphabet. The constants are read out of
// the package's own source rather than listed here, because a list in a
// test cannot notice a ninth constant — which is the failure this table
// exists to prevent.
func TestSourceVersionGrammarIsTotal(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read the package directory: %v", err)
	}
	fset := token.NewFileSet()
	var found int
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, entry.Name(), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", entry.Name(), err)
		}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, id := range vs.Names {
					if !strings.HasPrefix(id.Name, "Source") {
						continue
					}
					found++
					checkGrammarFor(t, id.Name)
				}
			}
		}
	}
	if found < 8 {
		t.Fatalf("found %d Source* constants, want at least the 8 documented source kinds — is the parse reaching toolbelt.go?", found)
	}
}

// checkGrammarFor asserts one source constant has a usable grammar. It
// resolves the constant's VALUE (the wire kind) from the exported name so
// the parse above does not have to evaluate the const block.
func checkGrammarFor(t *testing.T, constName string) {
	t.Helper()
	kinds := map[string]string{
		"SourceAqua":    SourceAqua,
		"SourceNpm":     SourceNpm,
		"SourcePip":     SourcePip,
		"SourceCargo":   SourceCargo,
		"SourceGo":      SourceGo,
		"SourceApt":     SourceApt,
		"SourceRelease": SourceRelease,
		"SourceManual":  SourceManual,
	}
	kind, known := kinds[constName]
	if !known {
		t.Errorf("%s is a new source constant: add it to this test and to sourceVersionGrammar", constName)
		return
	}
	g, ok := sourceVersionGrammar[kind]
	if !ok {
		t.Errorf("source kind %q (%s) has no entry in sourceVersionGrammar", kind, constName)
		return
	}
	if versionPatterns[g] == nil {
		t.Errorf("source kind %q (%s) names grammar %d, which has no pattern", kind, constName, g)
	}
}

// TestStore_VersionOnTheReadPath covers the half Add and Patch cannot
// reach. tools.json is hand-editable and re-read per operation, so a
// version that never went through either was the only one nothing
// checked — and under grammarForgeTag it becomes a path component. Both
// directions are pinned, because a read-path check that over-tightens
// bricks the boot it was added to protect.
func TestStore_VersionOnTheReadPath(t *testing.T) {
	cases := []struct {
		desc, source, version string
		load                  bool
	}{
		{"an apt epoch loads", "apt:openssh-client", "1:10.0p1-7+deb13u4", true},
		{"a tag loads", "aqua:cli/cli", "v2.96.0", true},
		{"an epoch on a tag source is refused", "aqua:cli/cli", "1:2.0", false},
		{"a traversing version is refused", "aqua:cli/cli", "../../etc", false},
		{"a bare dot-dot version is refused", "aqua:cli/cli", "..", false},
	}
	for _, c := range cases {
		t.Run(c.desc, func(t *testing.T) {
			dir := t.TempDir()
			doc := fmt.Sprintf(`{"version":%d,"tools":{"tool":{"source":%q,"version":%q}}}`,
				ManifestVersion, c.source, c.version)
			if err := os.WriteFile(filepath.Join(dir, "tools.json"), []byte(doc), 0o644); err != nil {
				t.Fatal(err)
			}
			m, err := newStore(dir, nil, slog.Default()).LoadManifest()
			if c.load {
				if err != nil {
					t.Fatalf("LoadManifest() refused %s %q: %v", c.source, c.version, err)
				}
				if got := m.Tools["tool"].Version; got != c.version {
					t.Errorf("loaded version = %q, want %q", got, c.version)
				}
				return
			}
			if err == nil {
				t.Fatalf("LoadManifest() accepted %s %q: %+v", c.source, c.version, m)
			}
			if !strings.Contains(err.Error(), "tools.tool.version: version is not") {
				t.Errorf("error %q does not name the refused row and field", err)
			}
		})
	}
}
