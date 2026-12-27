package toolbelt

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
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
	want := "aqua: version v3.0.0 is refused upstream: The version is too old. Please  [31mupgrade."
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

func TestResolveSpec_RefusesARepositoryThatIsNoGitHubName(t *testing.T) {
	sum := &AquaChecksum{Type: aquaTypeGitHubRelease, Asset: "sums.txt", Algorithm: "sha256"}
	files := []AquaFile{{Name: "t"}}
	defs := map[string]AquaPackage{
		"a release asset":      {Type: aquaTypeGitHubRelease, Asset: "t.tar.gz", Files: files},
		"a repository file":    {Type: aquaTypeGitHubContent, Path: "bin/t", Files: files},
		"a repository archive": {Type: aquaTypeGitHubArchive, Files: files},
		"a release checksum":   {Type: aquaTypeHTTP, URL: "https://example.com/t.tar.gz", Checksum: sum, Files: files},
	}
	for name, def := range defs {
		for _, bad := range []string{"", "MARK?x", "MARK/x", ".", "..", "-MARK", "MARK x", "MARK\u00e9"} {
			for _, field := range []string{"repo_owner", "repo_name"} {
				p := def
				p.RepoOwner, p.RepoName = "o", "r"
				if field == "repo_owner" {
					p.RepoOwner = bad
				} else {
					p.RepoName = bad
				}
				_, err := p.resolveSpecFor("v1.0.0", "amd64")
				if !errors.Is(err, errAquaRepo) || strings.Contains(err.Error(), "MARK") {
					t.Errorf("%s with %s %q: ResolveSpec = %v, want errAquaRepo naming no value", name, field, bad, err)
				}
				if err := p.Verify(); !errors.Is(err, errAquaRepo) || strings.Contains(err.Error(), "MARK") {
					t.Errorf("%s with %s %q: Verify = %v, want errAquaRepo naming no value", name, field, bad, err)
				}
			}
		}
	}
}

func TestResolveSpec_ChecksTheSelectedVariantsRepository(t *testing.T) {
	for name, tc := range map[string]struct {
		root, override  [2]string
		refused, served string
	}{
		"a bad override under a good root": {root: [2]string{"o", "r"}, override: [2]string{"", "MARK?x"}, refused: "1.0.0", served: "2.0.0"},
		"a good override under a bad root": {root: [2]string{"MARK?x", "r"}, override: [2]string{"o", ""}, refused: "2.0.0", served: "1.0.0"},
	} {
		p := &AquaPackage{
			Type: aquaTypeGitHubRelease, RepoOwner: tc.root[0], RepoName: tc.root[1], Asset: "t.tar.gz",
			Files: []AquaFile{{Name: "t"}}, VersionConstr: `Version startsWith "2."`,
			VersionOverrides: []AquaVersionOverride{{VersionConstr: "true", RepoOwner: tc.override[0], RepoName: tc.override[1]}},
		}
		if _, err := p.resolveSpecFor(tc.refused, "amd64"); !errors.Is(err, errAquaRepo) || strings.Contains(err.Error(), "MARK") {
			t.Errorf("%s: resolve %s = %v, want errAquaRepo naming no value", name, tc.refused, err)
		}
		spec, err := p.resolveSpecFor(tc.served, "amd64")
		if want := "https://github.com/o/r/releases/download/" + tc.served + "/t.tar.gz"; err != nil || spec.URL != want {
			t.Errorf("%s: resolve %s = %+v, %v, want %s", name, tc.served, spec, err, want)
		}
	}
}

func TestResolveSpec_FenceRefusalsNameNoRepository(t *testing.T) {
	for name, tc := range map[string]struct {
		want string
		p    AquaPackage
	}{
		"no asset":       {p: AquaPackage{NoAsset: true}, want: "aqua: version v1.0.0 ships no asset"},
		"another system": {p: AquaPackage{SupportedEnvs: []string{"darwin"}}, want: "aqua: version v1.0.0 is not available for linux/amd64"},
		"an error message": {
			p:    AquaPackage{VersionConstr: "false", VersionOverrides: []AquaVersionOverride{{VersionConstr: "true", ErrorMessage: new("withdrawn")}}},
			want: "aqua: version v1.0.0 is refused upstream: withdrawn",
		},
	} {
		p := tc.p
		p.Type, p.RepoOwner, p.RepoName, p.Asset = aquaTypeGitHubRelease, "OWNER-MARK", "REPO-MARK", "t.tar.gz"
		if _, err := p.resolveSpecFor("v1.0.0", "amd64"); err == nil || err.Error() != tc.want {
			t.Errorf("%s: ResolveSpec = %v, want %q", name, err, tc.want)
		}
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
	if _, err := p.resolveSpecFor("v1.6.0", "arm64"); err == nil || err.Error() != "aqua: version_overrides[0].overrides[0].type is not supported" {
		t.Errorf("resolve v1.6.0 linux/arm64 error = %v, want the go_install type refused", err)
	}
	if spec := resolveOrFatal(t, p, "v1.6.0", "amd64"); spec.URL != "https://github.com/josephburnett/jd/releases/download/v1.6.0/jd-amd64-linux" {
		t.Errorf("v1.6.0 linux/amd64 URL = %s, want the release asset", spec.URL)
	}
	if spec := resolveOrFatal(t, p, "v1.0.0", "amd64"); spec.URL != "https://github.com/josephburnett/jd/archive/refs/tags/v1.0.0.tar.gz" {
		t.Errorf("v1.0.0 URL = %s, want the repository archive", spec.URL)
	}
}

// TestResolveSpec_OverrideSwitchesTheRepository: a version override's
// repo_owner and repo_name replace the root's for that range, in the
// artifact URL, the checksum URL and the default binary name, as
// mintoolkit/mint's 1.40.11 range moves to slimtoolkit/slim.
func TestResolveSpec_OverrideSwitchesTheRepository(t *testing.T) {
	p := &AquaPackage{
		Type: aquaTypeGitHubRelease, RepoOwner: "mintoolkit", RepoName: "mint", VersionConstr: "false",
		Checksum: &AquaChecksum{Type: aquaTypeGitHubRelease, Asset: "sums.txt", Algorithm: "sha256"},
		VersionOverrides: []AquaVersionOverride{
			{VersionConstr: `Version == "1.40.10"`, RepoOwner: "slimtoolkit", ErrorMessage: new("withdrawn")},
			{VersionConstr: `Version == "1.40.11"`, RepoOwner: "slimtoolkit", RepoName: "slim", Asset: new("dist_{{.OS}}.tar.gz")},
			{VersionConstr: "true", Asset: new("dist_{{.OS}}.tar.gz")},
		},
	}
	spec := resolveOrFatal(t, p, "1.40.11", "amd64")
	if want := "https://github.com/slimtoolkit/slim/releases/download/1.40.11/dist_linux.tar.gz"; spec.URL != want {
		t.Errorf("1.40.11 URL = %s, want %s", spec.URL, want)
	}
	if want := "https://github.com/slimtoolkit/slim/releases/download/1.40.11/sums.txt"; spec.ChecksumURL != want {
		t.Errorf("1.40.11 checksum URL = %s, want %s", spec.ChecksumURL, want)
	}
	if len(spec.Files) != 1 || spec.Files[0].Name != "slim" {
		t.Errorf("1.40.11 files = %+v, want one binary named slim", spec.Files)
	}
	root := resolveOrFatal(t, p, "1.41.0", "amd64")
	if root.URL != "https://github.com/mintoolkit/mint/releases/download/1.41.0/dist_linux.tar.gz" {
		t.Errorf("1.41.0 URL = %s, want the root repository", root.URL)
	}
	if len(root.Files) != 1 || root.Files[0].Name != "mint" {
		t.Errorf("1.41.0 files = %+v, want one binary named mint", root.Files)
	}
	if _, err := p.resolveSpecFor("1.40.10", "amd64"); err == nil || err.Error() != "aqua: version 1.40.10 is refused upstream: withdrawn" {
		t.Errorf("resolve 1.40.10 error = %v, want the range's own refusal", err)
	}
}

// TestResolveSpec_DefaultFileNameIsThePackagesCommand: with no files declared,
// the one binary takes the last segment of the package name, as aqua's
// defaultCmdName does, so a package inside a repository is not published
// under the repository's name.
func TestResolveSpec_DefaultFileNameIsThePackagesCommand(t *testing.T) {
	for _, tc := range []struct {
		p    *AquaPackage
		name string
		want string
	}{
		{name: "a package inside a repository", want: "cfssljson", p: &AquaPackage{
			Type: aquaTypeGitHubRelease, Name: "cloudflare/cfssl/cfssljson", RepoOwner: "cloudflare", RepoName: "cfssl",
			Asset: "cfssljson_{{.OS}}_{{.Arch}}",
		}},
		{name: "an http package", want: "kubectl", p: &AquaPackage{
			Type: aquaTypeHTTP, Name: "kubernetes/kubernetes/kubectl", RepoOwner: "kubernetes", RepoName: "kubernetes",
			URL: "https://dl.k8s.io/{{.Version}}/bin/{{.OS}}/{{.Arch}}/kubectl",
		}},
		{name: "no package name", want: "r", p: &AquaPackage{
			Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r_{{.OS}}_{{.Arch}}",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := resolveOrFatal(t, tc.p, "v1.2.3", "amd64")
			if len(spec.Files) != 1 || spec.Files[0].Name != tc.want {
				t.Errorf("files = %+v, want one binary named %s", spec.Files, tc.want)
			}
		})
	}
}

// TestAquaDef_RefOutsideTheCatalogCannotInstall: an aqua ref with no catalog
// definition gets only its repository, enough to resolve a latest version,
// and its install is refused before anything is fetched.
func TestAquaDef_RefOutsideTheCatalogCannotInstall(t *testing.T) {
	p := newTestEngine(t, &Catalog{}).aquaDef("aqua:kubernetes/kubernetes/kubectl")
	if p == nil || p.RepoOwner != "kubernetes" || p.RepoName != "kubernetes" {
		t.Fatalf("aquaDef = %+v, want the kubernetes/kubernetes repository", p)
	}
	if _, err := p.ResolveSpec("v1.34.0"); err == nil || err.Error() != "aqua: github_release package without asset" {
		t.Errorf("ResolveSpec = %v, want the missing asset refused", err)
	}
}

// TestResolveSpec_OverridePrefixSelectsTheRange: an override's own
// version_prefix decides whether a tag is its range before its constraint is
// read, as aqua's SetVersion does, so a prefixed pin lands in its range.
func TestResolveSpec_OverridePrefixSelectsTheRange(t *testing.T) {
	// orf/gping and oxc-project/oxc/oxlint in aqua-registry, trimmed to the
	// branches these pins reach and pass.
	gping := &AquaPackage{
		Type: aquaTypeGitHubRelease, RepoOwner: "orf", RepoName: "gping", VersionConstr: "false",
		VersionOverrides: []AquaVersionOverride{
			{VersionConstr: `semver("<= 1.2.0")`, Asset: new("gping-old-{{.OS}}-{{.Arch}}.tar.gz")},
			{
				VersionConstr: `semver("<= 1.18.0")`, VersionPrefix: new("gping-"), Asset: new("gping-{{.OS}}-{{.Arch}}.{{.Format}}"),
				Format: new("tar.gz"), Replacements: &map[string]string{"amd64": "x86_64"},
				Overrides: []AquaOverride{{GOOS: "linux", GOArch: "amd64", Replacements: map[string]string{"linux": "Linux"}}},
			},
			{
				VersionConstr: "true", VersionPrefix: new("gping-"), Asset: new("gping-{{.OS}}-gnu-{{.Arch}}.{{.Format}}"),
				Format: new("tar.gz"), Replacements: &map[string]string{"amd64": "x86_64", "linux": "Linux"},
			},
		},
	}
	spec := resolveOrFatal(t, gping, "gping-v1.18.0", "amd64")
	if want := "https://github.com/orf/gping/releases/download/gping-v1.18.0/gping-Linux-x86_64.tar.gz"; spec.URL != want {
		t.Errorf("gping-v1.18.0 URL = %s, want %s", spec.URL, want)
	}
	oxlint := &AquaPackage{
		Type: aquaTypeGitHubRelease, RepoOwner: "oxc-project", RepoName: "oxc", VersionConstr: "false",
		VersionOverrides: []AquaVersionOverride{
			{VersionConstr: `semver("< 1.17.0")`, VersionPrefix: new("oxlint_v"), Asset: new("oxlint-{{.OS}}-{{.Arch}}-gnu.tar.gz")},
			{VersionConstr: `semver(">= 1.17.0") && semver("< 1.85.0")`, VersionPrefix: new("oxlint_v"), ErrorMessage: new("This version is unavailable.")},
			{VersionConstr: "true", VersionPrefix: new("oxlint_v"), Asset: new("oxlint-{{.Arch}}-{{.OS}}.tar.gz")},
		},
	}
	if _, err := oxlint.resolveSpecFor("oxlint_v1.18.0", "amd64"); err == nil || !strings.Contains(err.Error(), "is refused upstream: This version is unavailable.") {
		t.Errorf("resolve oxlint_v1.18.0 = %v, want upstream's refusal", err)
	}
}

// TestAquaPackageVerify: every variant a version can select resolves on
// both arches through the install path, so a range or platform override the
// installer cannot handle fails naming itself; a range upstream fences off,
// one another installer builds and one no version reaches are not checked.
func TestAquaPackageVerify(t *testing.T) {
	sum := func(typ, alg string) *AquaChecksum {
		return &AquaChecksum{Type: typ, Asset: "sums.txt", URL: "https://example.com/sums.txt", Algorithm: alg}
	}
	ranges := func(old AquaVersionOverride) *AquaPackage {
		old.VersionConstr = `semver("< 1.0.0")`
		return &AquaPackage{
			Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r_{{.OS}}_{{.Arch}}.tar.gz",
			VersionConstr:    "false",
			VersionOverrides: []AquaVersionOverride{old, {VersionConstr: "true", Checksum: sum(aquaTypeGitHubRelease, "sha256")}},
		}
	}
	// zephyr's shape (MaybeJustJames/zephyr in aqua-registry): a false root
	// and overrides that each admit only amd64 on linux.
	amd64Only := &AquaPackage{
		Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r_{{.OS}}.tar.gz", VersionConstr: "false",
		VersionOverrides: []AquaVersionOverride{
			{VersionConstr: `semver("<= 0.2.1")`, SupportedEnvs: []string{"darwin", "windows", "amd64"}},
			{VersionConstr: "true", SupportedEnvs: []string{"darwin", "windows", "amd64"}},
		},
	}
	both := []string{goarchAMD64, goarchARM64}
	cases := []struct {
		p      *AquaPackage
		name   string
		want   string
		arches []string
	}{
		{name: "every variant resolves", p: ranges(AquaVersionOverride{Checksum: sum(aquaTypeHTTP, "sha1")}), arches: both},
		{name: "a goarch no version installs on", p: amd64Only, arches: both, want: "aqua: no version installs on linux/arm64"},
		{name: "one goarch is enough when none is listed", p: amd64Only},
		{
			name: "a version_prefix that forms no release tag",
			p:    &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r.tar.gz", VersionPrefix: "release "},
			want: "aqua: version_prefix does not form a release tag (root)",
		},
		{
			name: "a command name with a control character",
			p:    &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r.tar.gz", Files: []AquaFile{{Name: "r\x1b[31m"}}},
			want: "aqua: files[].name contains a control character (root on linux/amd64)",
		},
		{
			name: "a default command name with a control character",
			p:    &AquaPackage{Type: aquaTypeGitHubRelease, Name: "o/r/k\nl", RepoOwner: "o", RepoName: "r", Asset: "r.tar.gz"},
			want: "aqua: name contains a control character (root on linux/amd64)",
		},
		{
			name: "an old range's algorithm", p: ranges(AquaVersionOverride{Checksum: sum(aquaTypeHTTP, "crc32")}),
			want: "aqua: version_overrides[0].checksum.algorithm is not supported (version_overrides[0] on linux/amd64)",
		},
		{
			name: "a root format an old range inherits",
			p: &AquaPackage{
				Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r.tar.gz", Format: "tlz4", VersionConstr: "false",
				VersionOverrides: []AquaVersionOverride{{VersionConstr: "true", Checksum: sum(aquaTypeGitHubRelease, "sha256")}},
			},
			want: "aqua: format is not supported (version_overrides[0] on linux/amd64)",
		},
		{
			name: "an old range's format", p: ranges(AquaVersionOverride{Format: new("tlz4")}),
			want: "aqua: version_overrides[0].format is not supported (version_overrides[0] on linux/amd64)",
		},
		{
			name: "an old range's checksum file format",
			p:    ranges(AquaVersionOverride{Checksum: &AquaChecksum{Type: aquaTypeHTTP, URL: "u", Algorithm: "sha256", FileFormat: "json"}}),
			want: "aqua: version_overrides[0].checksum.file_format is not supported (version_overrides[0] on linux/amd64)",
		},
		{
			name: "an arm64 override's checksum type",
			p: &AquaPackage{
				Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r.tar.gz",
				Overrides: []AquaOverride{{GOOS: "linux", GOArch: "arm64", Checksum: sum("gitlab_release", "sha256")}},
			},
			want: "aqua: overrides[0].checksum.type is not supported (root on linux/arm64)",
		},
		{
			name: "a musl override's format",
			p: &AquaPackage{
				Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r.tar.gz",
				Overrides: []AquaOverride{
					{GOOS: "linux", Variants: []AquaVariant{{Key: "libc", Value: "glibc"}}},
					{GOOS: "linux", Variants: []AquaVariant{{Key: "libc", Value: "musl"}}, Format: "tlz4"},
				},
			},
			want: "aqua: overrides[1].format is not supported (root on linux/amd64 musl)",
		},
		{
			name: "a template that does not execute",
			p:    &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r_{{.Nope}}.tar.gz"},
			want: "aqua: asset template failed to execute (root on linux/amd64)",
		},
		{
			name: "a root type the aqua source does not install",
			p:    &AquaPackage{Type: "go_install", RepoOwner: "o", RepoName: "r"},
			want: "aqua: type is not supported (root on linux/amd64)",
		},
		{name: "a range without an asset", p: ranges(AquaVersionOverride{NoAsset: new(true), Checksum: sum(aquaTypeHTTP, "crc32")})},
		{name: "a range refused upstream", p: ranges(AquaVersionOverride{ErrorMessage: new("too old"), Checksum: sum(aquaTypeHTTP, "crc32")})},
		{name: "a range for another platform", p: ranges(AquaVersionOverride{SupportedEnvs: []string{"darwin"}, Checksum: sum(aquaTypeHTTP, "crc32")})},
		{name: "a range another installer builds", p: ranges(AquaVersionOverride{Type: "cargo"})},
		{
			name: "overrides behind a root that matches every version",
			p: &AquaPackage{
				Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r.tar.gz",
				VersionOverrides: []AquaVersionOverride{{VersionConstr: "true", Checksum: sum(aquaTypeHTTP, "crc32")}},
			},
		},
		{
			name: "an override behind one that matches every version",
			p: func() *AquaPackage {
				p := ranges(AquaVersionOverride{})
				p.VersionOverrides = append(p.VersionOverrides, AquaVersionOverride{VersionConstr: "true", Checksum: sum(aquaTypeHTTP, "crc32")})
				return p
			}(),
		},
		{
			name: "no version installs on linux",
			p:    &AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r.zip", SupportedEnvs: []string{"darwin"}},
			want: "aqua: no version installs on linux",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.p.Verify(tc.arches...)
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("Verify = %v, want nil", err)
			case tc.want != "" && (err == nil || err.Error() != tc.want):
				t.Errorf("Verify = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestResolveSpec_AquaTemplateHelpers: the sprig helpers and variables
// registry templates use render as aqua renders them.
func TestResolveSpec_AquaTemplateHelpers(t *testing.T) {
	cases := []struct {
		name, url, file, version, want string
	}{
		{name: "semver parts", url: "https://example.com/maven-{{(semver .SemVer).Major}}/{{.SemVer}}/m.tar.gz", version: "maven-3.9.11", want: "https://example.com/maven-3/3.9.11/m.tar.gz"},
		{
			name:    "every semver accessor",
			url:     "https://example.com/{{with semver .SemVer}}{{.Major}}-{{.Minor}}-{{.Patch}}-{{.Prerelease}}-{{.Metadata}}-{{.Original}}{{end}}.zip",
			version: "maven-4.0.1-rc.2+b7", want: "https://example.com/4-0-1-rc.2-b7-4.0.1-rc.2+b7.zip",
		},
		{name: "splitList", url: `https://example.com/b-{{ index (splitList "." (trimV .Version)) 0 }}{{ index (splitList "." (trimV .Version)) 1 }}.zip`, version: "v2024.02.12", want: "https://example.com/b-202402.zip"},
		{name: "regexFind", url: `https://example.com/go-{{.Version | regexFind "^[^-]+"}}.tar.gz`, version: "1.24.0-1234", want: "https://example.com/go-1.24.0.tar.gz"},
		{name: "GOOS and GOARCH pass by the replacements", url: "https://example.com/{{.OS}}-{{.Arch}}-{{.GOOS}}-{{.GOARCH}}.tar.gz", version: "v1", want: "https://example.com/Linux-aarch64-linux-arm64.tar.gz"},
		{name: "FileName in files[].src", url: "https://example.com/t.tar.gz", file: "bin/{{.FileName}}-{{.GOARCH}}", version: "v1", want: "bin/tool-arm64"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &AquaPackage{
				Type: aquaTypeHTTP, RepoOwner: "o", RepoName: "r", URL: tc.url, VersionPrefix: "maven-",
				Replacements: map[string]string{"linux": "Linux", "arm64": "aarch64"},
				Files:        []AquaFile{{Name: "tool", Src: tc.file}},
			}
			spec := resolveOrFatal(t, p, tc.version, "arm64")
			got := spec.URL
			if tc.file != "" {
				got = spec.Files[0].Src
			}
			if got != tc.want {
				t.Errorf("rendered %q, want %q", got, tc.want)
			}
		})
	}
}

// TestResolveSpec_ChecksumReplacements: a checksum's replacements merge over
// the package's for its templates only, and an empty set renders with none,
// also once the definition has been through the catalog's JSON.
func TestResolveSpec_ChecksumReplacements(t *testing.T) {
	cases := []struct {
		repl map[string]string
		name string
		want string
	}{
		{name: "the package's when unset", want: "sums-Linux-x86_64.txt"},
		{name: "merged over the package's", repl: map[string]string{"linux": "lin"}, want: "sums-lin-x86_64.txt"},
		{name: "none when empty", repl: map[string]string{}, want: "sums-linux-amd64.txt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &AquaPackage{
				Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "r-{{.OS}}-{{.Arch}}.tar.gz",
				Replacements: map[string]string{"linux": "Linux", "amd64": "x86_64"},
				Checksum: &AquaChecksum{
					Type: aquaTypeGitHubRelease, Asset: "sums-{{.OS}}-{{.Arch}}.txt", Algorithm: "sha256", Replacements: tc.repl,
				},
			}
			data, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			var published AquaPackage
			if err := json.Unmarshal(data, &published); err != nil {
				t.Fatal(err)
			}
			spec := resolveOrFatal(t, &published, "v1", "amd64")
			if want := "https://github.com/o/r/releases/download/v1/" + tc.want; spec.ChecksumURL != want {
				t.Errorf("ChecksumURL after a catalog round trip = %s, want %s", spec.ChecksumURL, want)
			}
			if !strings.HasSuffix(spec.URL, "/r-Linux-x86_64.tar.gz") {
				t.Errorf("URL = %s, want the package's replacements", spec.URL)
			}
		})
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

// TestResolveSpec_OverrideMatchesEnvsAndVariants: an override's envs and
// libc variant decide whether it applies, as aqua's Override.Match does,
// and both survive the catalog's JSON.
func TestResolveSpec_OverrideMatchesEnvsAndVariants(t *testing.T) {
	src := &AquaPackage{
		Type: aquaTypeHTTP, RepoOwner: "o", RepoName: "r", Format: "tar.gz",
		URL:   "https://example.test/{{.Arch}}.tar.gz",
		Files: []AquaFile{{Name: "r", Src: "bin/r.sh"}},
		Overrides: []AquaOverride{
			{Envs: []string{"windows"}, Files: []AquaFile{{Name: "r", Src: "bin/r.bat"}}},
			{Envs: []string{}, URL: "https://example.test/never.tar.gz"},
			{GOOS: "linux", Variants: []AquaVariant{{Key: "libc", Value: "glibc"}}},
			{GOOS: "linux", Variants: []AquaVariant{{Key: "libc", Value: "musl"}}, URL: "https://example.test/{{.Arch}}-musl.tar.gz"},
			{Envs: []string{"linux/arm64"}, URL: "https://example.test/arm.tar.gz"},
		},
	}
	data, err := json.Marshal(src)
	if err != nil {
		t.Fatal(err)
	}
	var p AquaPackage
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ arch, libc, want string }{
		{"amd64", "glibc", "https://example.test/amd64.tar.gz"},
		{"amd64", "musl", "https://example.test/amd64-musl.tar.gz"},
		{"arm64", "musl", "https://example.test/arm64-musl.tar.gz"},
		{"arm64", "", "https://example.test/arm.tar.gz"},
	}
	for _, tc := range cases {
		d, err := p.flatten("v1.0.0")
		if err != nil {
			t.Fatal(err)
		}
		spec, err := d.spec(&p, "v1.0.0", tc.arch, tc.libc)
		if err != nil {
			t.Fatalf("spec linux/%s %q: %v", tc.arch, tc.libc, err)
		}
		if spec.URL != tc.want || len(spec.Files) != 1 || spec.Files[0].Src != "bin/r.sh" {
			t.Errorf("spec linux/%s %q = %s %+v, want %s with bin/r.sh", tc.arch, tc.libc, spec.URL, spec.Files, tc.want)
		}
	}
}

func TestDetectLibc(t *testing.T) {
	cases := []struct {
		want  string
		paths []string
	}{
		{want: "musl", paths: []string{"/lib/ld-musl-aarch64.so.1", "/lib/ld-linux-aarch64.so.1"}},
		{want: "glibc", paths: []string{"/lib64/ld-linux-x86-64.so.2"}},
		{want: ""},
	}
	for _, tc := range cases {
		if got := detectLibc(func(p string) bool { return slices.Contains(tc.paths, p) }); got != tc.want {
			t.Errorf("detectLibc(%v) = %q, want %q", tc.paths, got, tc.want)
		}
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
			want: "aqua: version_overrides[0].checksum.file_format is not supported",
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

// TestHTTPSURL pins that no part ends the path or reads as an escape, and that
// a tag or a path keeps its slashes.
func TestHTTPSURL(t *testing.T) {
	for want, parts := range map[string][]string{
		"https://github.com/o/r/releases/download/cli/v1.2.0/a.tar.gz":      {"o/r", "releases/download", "cli/v1.2.0", "a.tar.gz"},
		"https://github.com/o/r/releases/download/v1/a%3Fb%23c%25d%20e.zip": {"o/r", "releases/download", "v1", "a?b#c%d e.zip"},
		"https://github.com/o/r/archive/refs/tags/v1+build.tar.gz":          {"o/r", "archive/refs/tags", "v1+build.tar.gz"},
	} {
		if got := httpsURL("github.com", parts...); got != want {
			t.Errorf("httpsURL(%q) = %s, want %s", parts, got, want)
		}
	}
}

// TestResolveSpec_EscapesWhatADefinitionNames pins the escaping where the
// addresses are made: the download, its checksum and a repository file.
func TestResolveSpec_EscapesWhatADefinitionNames(t *testing.T) {
	release := &AquaPackage{
		Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: "a b#c.zip", Format: "zip",
		Checksum: &AquaChecksum{Type: aquaTypeGitHubRelease, Asset: "sums?.txt", FileFormat: "raw", Algorithm: algSHA256},
	}
	spec, err := release.ResolveSpec("v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://github.com/o/r/releases/download/v1.0.0/a%20b%23c.zip"; spec.URL != want {
		t.Errorf("URL = %s, want %s", spec.URL, want)
	}
	if want := "https://github.com/o/r/releases/download/v1.0.0/sums%3F.txt"; spec.ChecksumURL != want {
		t.Errorf("ChecksumURL = %s, want %s", spec.ChecksumURL, want)
	}
	content := &AquaPackage{Type: aquaTypeGitHubContent, RepoOwner: "o", RepoName: "r", Path: "bin/a b#c", Format: "raw"}
	if spec, err = content.ResolveSpec("v1.0.0"); err != nil {
		t.Fatal(err)
	}
	if want := "https://raw.githubusercontent.com/o/r/v1.0.0/bin/a%20b%23c"; spec.URL != want {
		t.Errorf("URL = %s, want %s", spec.URL, want)
	}
}
