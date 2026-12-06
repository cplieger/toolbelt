package toolbelt

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loadFixture parses a real aqua-registry package file from testdata.
// The fixtures are verbatim copies of upstream registry.yaml files, so
// these tests double as a guard on the YAML struct tags the catalog
// compiler relies on.
func loadFixture(t *testing.T, name string) *AquaPackage {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var doc struct {
		Packages []AquaPackage `json:"packages"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parse fixture %s: %v", name, err)
	}
	if len(doc.Packages) != 1 {
		t.Fatalf("fixture %s: want 1 package, got %d", name, len(doc.Packages))
	}
	return &doc.Packages[0]
}

func resolveOrFatal(t *testing.T, p *AquaPackage, version, arch string) *InstallSpec {
	t.Helper()
	spec, err := p.resolveSpecFor(version, arch)
	if err != nil {
		t.Fatalf("resolve %s %s/%s: %v", version, "linux", arch, err)
	}
	return spec
}

func TestResolveSpec_GH_CatchAllOverride(t *testing.T) {
	p := loadFixture(t, "gh.json")
	spec := resolveOrFatal(t, p, "v2.96.0", "amd64")

	wantURL := "https://github.com/cli/cli/releases/download/v2.96.0/gh_2.96.0_linux_amd64.tar.gz"
	if spec.URL != wantURL {
		t.Errorf("URL = %s, want %s", spec.URL, wantURL)
	}
	// The linux goos override flips the root zip format to tar.gz.
	if spec.Format != "tar.gz" {
		t.Errorf("Format = %s, want tar.gz", spec.Format)
	}
	if len(spec.Files) != 1 || spec.Files[0].Name != "gh" {
		t.Fatalf("Files = %+v, want one gh entry", spec.Files)
	}
	if spec.Files[0].Src != "gh_2.96.0_linux_amd64/bin/gh" {
		t.Errorf("Files[0].Src = %s", spec.Files[0].Src)
	}
	wantSum := "https://github.com/cli/cli/releases/download/v2.96.0/gh_2.96.0_checksums.txt"
	if spec.ChecksumURL != wantSum {
		t.Errorf("ChecksumURL = %s, want %s", spec.ChecksumURL, wantSum)
	}
	if spec.ChecksumAlg != "sha256" {
		t.Errorf("ChecksumAlg = %s, want sha256", spec.ChecksumAlg)
	}
}

func TestResolveSpec_GH_OldVersionRange(t *testing.T) {
	p := loadFixture(t, "gh.json")
	// 2.25.0 falls in the semver("<= 2.27.0") override: tar.gz format,
	// macOS replacement only affects darwin — linux stays linux.
	spec := resolveOrFatal(t, p, "v2.25.0", "arm64")
	wantURL := "https://github.com/cli/cli/releases/download/v2.25.0/gh_2.25.0_linux_arm64.tar.gz"
	if spec.URL != wantURL {
		t.Errorf("URL = %s, want %s", spec.URL, wantURL)
	}
}

func TestResolveSpec_Shellcheck_ArchReplacements(t *testing.T) {
	p := loadFixture(t, "shellcheck.json")
	spec := resolveOrFatal(t, p, "v0.11.0", "arm64")
	wantURL := "https://github.com/koalaman/shellcheck/releases/download/v0.11.0/shellcheck-v0.11.0.linux.aarch64.tar.xz"
	if spec.URL != wantURL {
		t.Errorf("URL = %s, want %s", spec.URL, wantURL)
	}
	if spec.Format != "tar.xz" {
		t.Errorf("Format = %s, want tar.xz", spec.Format)
	}
	if spec.Files[0].Src != "shellcheck-v0.11.0/shellcheck" {
		t.Errorf("Files[0].Src = %s", spec.Files[0].Src)
	}

	amd := resolveOrFatal(t, p, "v0.11.0", "amd64")
	wantAmd := "https://github.com/koalaman/shellcheck/releases/download/v0.11.0/shellcheck-v0.11.0.linux.x86_64.tar.xz"
	if amd.URL != wantAmd {
		t.Errorf("amd64 URL = %s, want %s", amd.URL, wantAmd)
	}
}

func TestResolveSpec_Shellcheck_NoAssetRange(t *testing.T) {
	p := loadFixture(t, "shellcheck.json")
	if _, err := p.resolveSpecFor("v0.4.0", "amd64"); err == nil {
		t.Fatal("want error for no_asset version range")
	}
}

// TestResolveSpec_ErrorMessageRefusesTheRange: a version override carrying
// error_message refuses its range with upstream's text on one clean line,
// and leaves the root's versions resolvable.
func TestResolveSpec_ErrorMessageRefusesTheRange(t *testing.T) {
	p := &AquaPackage{
		Type: aquaTypeGitHubRelease, RepoOwner: "sharkdp", RepoName: "fd",
		Asset:         "fd-{{.Version}}-{{.Arch}}-{{.OS}}.tar.gz",
		VersionConstr: `semver(">= 8.3.0")`,
		VersionOverrides: []AquaVersionOverride{{
			VersionConstr: `semver("<= 3.1.0")`,
			ErrorMessage:  new("The version is too old.\nPlease \x1b[31mupgrade.\n"),
		}},
	}
	_, err := p.resolveSpecFor("v3.0.0", "amd64")
	want := "aqua: sharkdp/fd v3.0.0 is refused upstream: The version is too old. Please  [31mupgrade."
	if err == nil || err.Error() != want {
		t.Errorf("resolve v3.0.0 error = %v, want %q", err, want)
	}
	if _, err := p.resolveSpecFor("v8.3.0", "amd64"); err != nil {
		t.Errorf("resolve v8.3.0 = %v, want the root asset", err)
	}
}

func TestResolveSpec_Shellcheck_OldRange_SupportedEnvs(t *testing.T) {
	p := loadFixture(t, "shellcheck.json")
	// v0.5.0 sits in the <= 0.6.0 override whose supported_envs are
	// linux/amd64 + windows: amd64 resolves, arm64 refuses.
	spec := resolveOrFatal(t, p, "v0.5.0", "amd64")
	wantURL := "https://github.com/koalaman/shellcheck/releases/download/v0.5.0/shellcheck-v0.5.0.linux.x86_64.tar.xz"
	if spec.URL != wantURL {
		t.Errorf("URL = %s, want %s", spec.URL, wantURL)
	}
	if _, err := p.resolveSpecFor("v0.5.0", "arm64"); err == nil {
		t.Fatal("want unsupported-env error for arm64 at v0.5.0")
	}
}

// TestResolveSpec_GitHubArchive: a github_archive package downloads the
// repository's tar.gz at the tag, whatever format it declares, and its files
// sit under the archive's top directory.
func TestResolveSpec_GitHubArchive(t *testing.T) {
	p := &AquaPackage{
		Type: aquaTypeGitHubArchive, RepoOwner: "bats-core", RepoName: "bats-core", Format: "zip",
		Files: []AquaFile{{Name: "bats", Src: "bats-core-{{trimV .Version}}/bin/bats"}},
	}
	spec := resolveOrFatal(t, p, "v1.11.1", "arm64")
	if want := "https://github.com/bats-core/bats-core/archive/refs/tags/v1.11.1.tar.gz"; spec.URL != want {
		t.Errorf("URL = %s, want %s", spec.URL, want)
	}
	if spec.Format != "tar.gz" {
		t.Errorf("Format = %q, want tar.gz", spec.Format)
	}
	if len(spec.Files) != 1 || spec.Files[0].Src != "bats-core-1.11.1/bin/bats" {
		t.Errorf("Files = %+v, want bats at bats-core-1.11.1/bin/bats", spec.Files)
	}
}

// TestResolveSpec_OverrideSwitchesTheType: a version or platform override's
// type replaces the package's, so a range aqua builds with go install is
// refused rather than resolved as a release asset.
func TestResolveSpec_OverrideSwitchesTheType(t *testing.T) {
	p := &AquaPackage{
		Type: aquaTypeGitHubRelease, RepoOwner: "josephburnett", RepoName: "jd",
		Asset: "jd-{{.Arch}}-{{.OS}}", VersionConstr: `semver(">= 2.0.0")`,
		VersionOverrides: []AquaVersionOverride{
			{VersionConstr: `semver(">= 1.5.0")`, Overrides: []AquaOverride{{GOOS: "linux", GOArch: "arm64", Type: "go_install"}}},
			{VersionConstr: "true", Type: aquaTypeGitHubArchive},
		},
	}
	if _, err := p.resolveSpecFor("v1.6.0", "arm64"); err == nil || !strings.Contains(err.Error(), `unsupported package type "go_install"`) {
		t.Errorf("resolve v1.6.0 linux/arm64 error = %v, want the go_install type refused", err)
	}
	if spec := resolveOrFatal(t, p, "v1.6.0", "amd64"); spec.URL != "https://github.com/josephburnett/jd/releases/download/v1.6.0/jd-amd64-linux" {
		t.Errorf("v1.6.0 linux/amd64 URL = %s, want the release asset", spec.URL)
	}
	if spec := resolveOrFatal(t, p, "v1.0.0", "amd64"); spec.URL != "https://github.com/josephburnett/jd/archive/refs/tags/v1.0.0.tar.gz" {
		t.Errorf("v1.0.0 URL = %s, want the repository archive", spec.URL)
	}
}

func TestResolveSpec_Node_HTTPType(t *testing.T) {
	p := loadFixture(t, "node.json")
	spec := resolveOrFatal(t, p, "v24.13.0", "amd64")
	wantURL := "https://nodejs.org/dist/v24.13.0/node-v24.13.0-linux-x64.tar.gz"
	if spec.URL != wantURL {
		t.Errorf("URL = %s, want %s", spec.URL, wantURL)
	}
	// arm64 has no replacement entry: stays arm64.
	arm := resolveOrFatal(t, p, "v24.13.0", "arm64")
	wantArm := "https://nodejs.org/dist/v24.13.0/node-v24.13.0-linux-arm64.tar.gz"
	if arm.URL != wantArm {
		t.Errorf("arm URL = %s, want %s", arm.URL, wantArm)
	}
	// The current (catch-all) override ships node/npm/npx files.
	if len(spec.Files) != 3 {
		t.Fatalf("Files = %+v, want 3", spec.Files)
	}
	if spec.Files[1].Name != "npm" || spec.Files[1].Src != "node-v24.13.0-linux-x64/bin/npm" {
		t.Errorf("npm file = %+v", spec.Files[1])
	}
}

func TestResolveSpec_Go_TrimPrefixTemplate(t *testing.T) {
	p := loadFixture(t, "go.json")
	spec := resolveOrFatal(t, p, "go1.23.4", "amd64")
	wantURL := "https://golang.org/dl/go1.23.4.linux-amd64.tar.gz"
	if spec.URL != wantURL {
		t.Errorf("URL = %s, want %s", spec.URL, wantURL)
	}
	if spec.Files[0].Name != "go" || spec.Files[0].Src != "go/bin/go" {
		t.Errorf("Files[0] = %+v", spec.Files[0])
	}
}

func TestResolveSpec_GolangciLint_Checksum(t *testing.T) {
	p := loadFixture(t, "golangci-lint.json")
	spec := resolveOrFatal(t, p, "v2.12.2", "arm64")
	wantURL := "https://github.com/golangci/golangci-lint/releases/download/v2.12.2/golangci-lint-2.12.2-linux-arm64.tar.gz"
	if spec.URL != wantURL {
		t.Errorf("URL = %s, want %s", spec.URL, wantURL)
	}
	if spec.ChecksumURL == "" {
		t.Error("want a checksum URL for golangci-lint")
	}
}

func TestEvalVersionFilter_GoTags(t *testing.T) {
	p := loadFixture(t, "go.json")
	cases := []struct {
		tag  string
		want bool
	}{
		{"go1.23.4", true},
		{"go1.24rc1", false},
		{"go1.22beta2", false},
		{"weekly.2011-11-01", false},
	}
	for _, c := range cases {
		if got := evalVersionFilter(p.VersionFilter, c.tag, p.VersionPrefix); got != c.want {
			t.Errorf("filter(%q) = %v, want %v", c.tag, got, c.want)
		}
	}
}

func TestEvalConstraint(t *testing.T) {
	cases := []struct {
		constraint string
		version    string
		want       bool
	}{
		{"true", "v1.0.0", true},
		{"", "v1.0.0", true},
		{"false", "v1.0.0", false},
		{`semver("<= 2.27.0")`, "v2.25.0", true},
		{`semver("<= 2.27.0")`, "v2.28.0", false},
		{`semver(">= 1.0.0")`, "v0.9.0", false},
		{`semver("< 2.0.0")`, "not-a-version", false},
		{"garbage(((", "v1.0.0", false},
	}
	for _, c := range cases {
		if got := evalConstraint(c.constraint, c.version, ""); got != c.want {
			t.Errorf("evalConstraint(%q, %q) = %v, want %v", c.constraint, c.version, got, c.want)
		}
	}
}

func TestEnvSupported(t *testing.T) {
	cases := []struct {
		envs []string
		arch string
		want bool
	}{
		{nil, "amd64", true},
		{[]string{"darwin", "windows"}, "amd64", false},
		{[]string{"darwin", "windows", "amd64"}, "amd64", true},
		{[]string{"linux/amd64"}, "arm64", false},
		{[]string{"linux"}, "arm64", true},
		{[]string{"all"}, "arm64", true},
	}
	for _, c := range cases {
		if got := envSupported(c.envs, c.arch); got != c.want {
			t.Errorf("envSupported(%v, %s) = %v, want %v", c.envs, c.arch, got, c.want)
		}
	}
}

// TestResolveSpec_InfersTheFormatFromTheAssetName pins aqua's rule for a
// definition with no format field: the format is the asset name's
// extension, never raw by default, and {{.AssetWithoutExt}} strips that
// same extension. The catalog carries 25 such definitions (prometheus,
// crictl, d2, gdu, ...) and every one of them installed its tarball as the
// binary while the default was raw.
func TestResolveSpec_InfersTheFormatFromTheAssetName(t *testing.T) {
	p := &AquaPackage{
		Type: aquaTypeGitHubRelease, RepoOwner: "astral-sh", RepoName: "uv",
		Asset: "uv-{{.Arch}}-unknown-linux-gnu.tar.gz",
		Files: []AquaFile{{Name: "uv", Src: "{{.AssetWithoutExt}}/uv"}},
	}
	spec := resolveOrFatal(t, p, "0.9.0", "amd64")
	if spec.Format != "tar.gz" {
		t.Errorf("Format = %q, want tar.gz inferred from the asset name", spec.Format)
	}
	if want := "uv-amd64-unknown-linux-gnu/uv"; spec.Files[0].Src != want {
		t.Errorf("Files[0].Src = %q, want %q", spec.Files[0].Src, want)
	}

	// A declared format still wins over the name, whatever the name says.
	p.Format = formatRaw
	if got := resolveOrFatal(t, p, "0.9.0", "amd64").Format; got != formatRaw {
		t.Errorf("Format with an explicit raw = %q, want %q", got, formatRaw)
	}
}

// TestResolveSpec_CanonicalisesADeclaredShortFormat pins the split between
// the two readers of a declared format: {{.Format}} renders the spelling the
// definition chose, because that spelling is part of the asset name upstream
// published, while InstallSpec.Format carries the long name the extractor
// switches on.
func TestResolveSpec_CanonicalisesADeclaredShortFormat(t *testing.T) {
	cases := map[string]string{
		"tgz": "tar.gz", "tbz": "tar.bz2", "tbz2": "tar.bz2", "txz": "tar.xz",
	}
	for declared, want := range cases {
		t.Run(declared, func(t *testing.T) {
			p := &AquaPackage{
				Type: aquaTypeHTTP, RepoOwner: "vendor", RepoName: "tool",
				URL:    "https://example.test/tool-{{.Arch}}.{{.Format}}",
				Format: declared,
			}
			spec := resolveOrFatal(t, p, "v1.0.0", "amd64")
			if wantURL := "https://example.test/tool-amd64." + declared; spec.URL != wantURL {
				t.Errorf("URL = %q, want %q ({{.Format}} renders the declared spelling)", spec.URL, wantURL)
			}
			if spec.Format != want {
				t.Errorf("Format = %q, want %q", spec.Format, want)
			}
		})
	}
}

// TestResolveSpec_ArchOverrideBelongsToItsOwnArch pins the goos/goarch
// override match. Applying another architecture's override downloads a
// binary that cannot run on this machine — the failure surfaces later, as
// an unrunnable tool, with nothing pointing back at the definition.
func TestResolveSpec_ArchOverrideBelongsToItsOwnArch(t *testing.T) {
	p := &AquaPackage{
		Type:      aquaTypeHTTP,
		RepoOwner: "vendor",
		RepoName:  "tool",
		URL:       "https://example.test/tool-{{.Arch}}.tar.gz",
		Format:    "tar.gz",
		Overrides: []AquaOverride{
			{GOArch: "arm64", URL: "https://example.test/arm/tool-{{.Arch}}.tar.gz"},
			{GOArch: "amd64", URL: "https://example.test/intel/tool-{{.Arch}}.tar.gz"},
		},
	}
	cases := []struct {
		arch string
		want string
	}{
		{arch: "amd64", want: "https://example.test/intel/tool-amd64.tar.gz"},
		{arch: "arm64", want: "https://example.test/arm/tool-arm64.tar.gz"},
	}
	for _, tc := range cases {
		t.Run(tc.arch, func(t *testing.T) {
			spec := resolveOrFatal(t, p, "v1.0.0", tc.arch)
			if spec.URL != tc.want {
				t.Errorf("resolveSpecFor(v1.0.0, %s).URL = %s, want %s", tc.arch, spec.URL, tc.want)
			}
		})
	}
}

// TestResolveSpec_Shellcheck_OverrideReplacementsMergeOntoTheBase covers
// the merge aqua's semantics require: the v0.9.0 override declares
// amd64->x86_64 and its linux override adds arm64->aarch64. Replacing the
// base map instead of merging loses one architecture's asset name, and
// dropping the override's entries loses the other.
func TestResolveSpec_Shellcheck_OverrideReplacementsMergeOntoTheBase(t *testing.T) {
	p := loadFixture(t, "shellcheck.json")
	cases := []struct {
		arch string
		want string
	}{
		{arch: "arm64", want: "https://github.com/koalaman/shellcheck/releases/download/v0.9.0/shellcheck-v0.9.0.linux.aarch64.tar.xz"},
		{arch: "amd64", want: "https://github.com/koalaman/shellcheck/releases/download/v0.9.0/shellcheck-v0.9.0.linux.x86_64.tar.xz"},
	}
	for _, tc := range cases {
		t.Run(tc.arch, func(t *testing.T) {
			spec := resolveOrFatal(t, p, "v0.9.0", tc.arch)
			if spec.URL != tc.want {
				t.Errorf("resolveSpecFor(v0.9.0, %s).URL = %s, want %s", tc.arch, spec.URL, tc.want)
			}
		})
	}
}

// TestCheckTemplates_ChecksumPattern compiles every enabled checksum's
// file format pattern, at the root and in both override levels, naming
// the field without quoting the pattern.
func TestCheckTemplates_ChecksumPattern(t *testing.T) {
	const marker = "patMARKER"
	bad := &AquaChecksum{FileFormat: checksumFormatRegexp, Pattern: &AquaChecksumPattern{Checksum: "(" + marker}}
	off := false
	disabled := &AquaChecksum{Enabled: &off, FileFormat: checksumFormatRegexp, Pattern: &AquaChecksumPattern{Checksum: "(" + marker}}
	good := &AquaChecksum{FileFormat: checksumFormatRegexp, Pattern: &AquaChecksumPattern{Checksum: "^([0-9a-f]+)", File: `\s(\S+)$`}}
	cases := map[string]struct {
		p    AquaPackage
		want string
	}{
		"a valid pattern":                 {p: AquaPackage{Checksum: good}},
		"a disabled checksum is not read": {p: AquaPackage{Checksum: disabled}},
		"the root":                        {p: AquaPackage{Checksum: bad}, want: "aqua: checksum.pattern.checksum does not compile"},
		"a platform override": {
			p:    AquaPackage{Checksum: good, Overrides: []AquaOverride{{GOOS: "linux", Checksum: bad}}},
			want: "aqua: overrides[0].checksum.pattern.checksum does not compile",
		},
		"a version override's platform override": {
			p: AquaPackage{VersionOverrides: []AquaVersionOverride{{}, {
				Checksum: good, Overrides: []AquaOverride{{GOOS: "linux", Checksum: bad}},
			}}},
			want: "aqua: version_overrides[1].overrides[0].checksum.pattern.checksum does not compile",
		},
		"an unknown file format": {
			p:    AquaPackage{VersionOverrides: []AquaVersionOverride{{Checksum: &AquaChecksum{FileFormat: "yaml"}}}},
			want: `aqua: version_overrides[0].checksum.file_format "yaml" is not supported`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := tc.p.CheckTemplates()
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("CheckTemplates = %v, want nil", err)
			case tc.want != "" && (err == nil || err.Error() != tc.want):
				t.Errorf("CheckTemplates = %v, want %q", err, tc.want)
			}
		})
	}
}
