package toolbelt

import (
	"bufio"
	"cmp"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
)

func chooseReleaseAsset(assets []string, tool, goarch string) (assetChoice, error) {
	return chooseReleaseAssetNamed(assets, []string{tool}, goarch)
}

// fixtureAssets reads one testdata/release-assets/<tool>.txt: leading
// "# " lines are provenance, the rest are asset names as the forge
// reported them.
func fixtureAssets(t *testing.T, path string) (assets []string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		assets = append(assets, line)
	}
	return assets
}

// TestChooseReleaseAsset_OverTheRealCorpus is the ship requirement:
// every repository the release source serves, with its real asset
// list, on both architectures. Exists because selection ORDER cannot be
// reasoned about from examples — ordering architecture before the
// single-candidate rule looked obviously right and lost 19 repositories
// on amd64, found only by running the whole population. A repository
// that stops resolving is a finding to read, not a failure to silence.
func TestChooseReleaseAsset_OverTheRealCorpus(t *testing.T) {
	dir := filepath.Join("testdata", "release-assets")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) < 100 {
		t.Fatalf("only %d fixtures; the corpus is the point of this test", len(entries))
	}

	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			var resolved, unresolved []string
			for _, de := range entries {
				if de.IsDir() || !strings.HasSuffix(de.Name(), ".txt") {
					continue
				}
				tool := strings.TrimSuffix(de.Name(), ".txt")
				assets := fixtureAssets(t, filepath.Join(dir, de.Name()))
				if len(assets) == 0 {
					continue // no release published; nothing to choose from
				}
				choice, err := chooseReleaseAsset(assets, tool, arch)
				if err != nil {
					unresolved = append(unresolved, tool)
					continue
				}
				resolved = append(resolved, tool)
				// Whatever it picked must be something it would agree to
				// install, or the matcher contradicts its own first rule.
				if !releaseInstallableShape(choice.Asset) {
					t.Errorf("%s: chose %q, which is not an installable shape", tool, choice.Asset)
				}
				if releaseMovingName(choice.Asset) {
					t.Errorf("%s: chose %q, whose bytes move under a fixed name", tool, choice.Asset)
				}
				if hasAnyToken(choice.Asset, releaseForeignOS) {
					t.Errorf("%s: chose %q, which names another OS", tool, choice.Asset)
				}
				if hasAnyToken(choice.Asset, releaseForeignArch[arch]) {
					t.Errorf("%s: chose %q on %s, which names another architecture", tool, choice.Asset, arch)
				}
			}
			sort.Strings(unresolved)
			t.Logf("linux/%s: %d resolved, %d unresolved: %s",
				arch, len(resolved), len(unresolved), strings.Join(unresolved, " "))
			// A floor rather than an exact count: upstreams re-shape their
			// releases and the corpus is a snapshot. Well below what is
			// measured today, high enough that a broken rule cannot pass.
			const floor = 100
			if len(resolved) < floor {
				t.Errorf("resolved only %d of %d on linux/%s (< %d)", len(resolved), len(entries), arch, floor)
			}
		})
	}
}

// TestChooseReleaseAsset_UntaggedBinaryStaysEligible pins the ordering
// regression: an untagged name must pass THROUGH the OS/architecture
// rules rather than requiring a positive match, or a release shipping
// one bare linux binary is rejected outright.
//
// A prior draft short-circuited on a single remaining candidate instead;
// the corpus showed that skips the architecture test, so certstrap,
// hledger and janet (amd64-only) installed their amd64 asset on arm64.
//
// The fixture deliberately holds no linux-TAGGED sibling — a prior
// version's `yt-dlp_linux.zip` let releasePreferNativeOS decide the case
// instead, leaving this property unmeasured. That preference has its
// own test.
func TestChooseReleaseAsset_UntaggedBinaryStaysEligible(t *testing.T) {
	assets := []string{
		"SHA2-256SUMS", "SHA2-256SUMS.sig", "SHA2-512SUMS",
		"yt-dlp", "yt-dlp.exe", "yt-dlp_macos",
	}
	for _, arch := range []string{"amd64", "arm64"} {
		got, err := chooseReleaseAsset(assets, "yt-dlp", arch)
		if err != nil {
			t.Fatalf("linux/%s: %v", arch, err)
		}
		if got.Asset != "yt-dlp" {
			t.Errorf("linux/%s: chose %q, want the bare linux binary %q", arch, got.Asset, "yt-dlp")
		}
	}

	// The other half of the same rule: an asset that names an architecture
	// EXPLICITLY must still be refused for the other one, even when it is
	// the only linux asset in the release.
	amd64Only := []string{"certstrap-darwin-amd64", "certstrap-linux-amd64", "certstrap-windows-amd64"}
	if got, err := chooseReleaseAsset(amd64Only, "certstrap", "amd64"); err != nil || got.Asset != "certstrap-linux-amd64" {
		t.Errorf("amd64: got %q, %v; want certstrap-linux-amd64", got.Asset, err)
	}
	if _, err := chooseReleaseAsset(amd64Only, "certstrap", "arm64"); err == nil {
		t.Error("an amd64-only release resolved on arm64")
	}
}

// TestReleaseInstallableShape_VersionDotsAreNotAnExtension covers a defect
// the corpus found in this matcher's first draft. mint publishes
// `mint-0.29.0-linux-x86_64`, and path.Ext reports its last dot-suffix as
// ".0-linux-x86_64", so testing for "no extension" that way made a bare
// binary read as metadata and refused the only linux asset in the release.
func TestReleaseInstallableShape_VersionDotsAreNotAnExtension(t *testing.T) {
	bare := []string{
		"mint-0.29.0-linux-x86_64",
		"tool-1.2.3-linux-amd64",
		"yt-dlp",
		"docker-compose-linux-x86_64",
	}
	for _, a := range bare {
		if !releaseInstallableShape(a) {
			t.Errorf("releaseInstallableShape(%q) = false; it is a bare binary", a)
		}
	}
	// A real extension is alphanumeric, which is the whole discriminator.
	if releaseTrailingExt("tool-0.29.0-linux-x86_64") != "" {
		t.Error("a version fragment was read as a file extension")
	}
	if got := releaseTrailingExt("tool.sha256"); got != "sha256" {
		t.Errorf("releaseTrailingExt(tool.sha256) = %q, want sha256", got)
	}
}

// TestChooseReleaseAsset_AcceptsSingleFileCompression covers the
// allow-list matching what the extractor can actually do. elm and workerd
// publish one gzipped binary rather than an archive, and extract.go has
// handled that shape all along, so omitting it made the matcher narrower
// than the engine for no reason.
func TestChooseReleaseAsset_AcceptsSingleFileCompression(t *testing.T) {
	assets := []string{
		"workerd-darwin-64.gz", "workerd-linux-64.gz",
		"workerd-linux-arm64.gz", "workerd-windows-64.gz",
	}
	for arch, want := range map[string]string{
		"amd64": "workerd-linux-64.gz",
		"arm64": "workerd-linux-arm64.gz",
	} {
		got, err := chooseReleaseAsset(assets, "workerd", arch)
		if err != nil {
			t.Fatalf("linux/%s: %v", arch, err)
		}
		if got.Asset != want {
			t.Errorf("linux/%s: chose %q, want %q", arch, got.Asset, want)
		}
	}
}

// TestReleaseMovingName covers what cannot be pinned, and what only looks
// that way. odin publishes odin-linux-amd64-dev-2026-08.tar.gz, a dated
// build whose bytes never change, so refusing every "-dev-" cost a
// repository for no gain.
func TestReleaseMovingName(t *testing.T) {
	for _, moving := range []string{
		"rustfs-linux-x86_64-latest.zip", "tool_latest.tar.gz",
		"tool-nightly-linux.tar.gz", "tool-edge.zip", "tool-canary.tar.gz",
	} {
		if !releaseMovingName(moving) {
			t.Errorf("releaseMovingName(%q) = false, want true", moving)
		}
	}
	for _, pinned := range []string{
		"odin-linux-amd64-dev-2026-08.tar.gz",
		"tool-v1.2.3-linux-amd64.tar.gz",
		"tool-linux-amd64-devel-1.0.tar.gz",
	} {
		if releaseMovingName(pinned) {
			t.Errorf("releaseMovingName(%q) = true; its bytes do not move", pinned)
		}
	}
}

// TestChooseReleaseAsset_ArchMatchingIsTokenBoundary covers the substring
// trap: "x64" appears inside "linux64", so a Contains test reads a name
// that mentions no architecture as naming amd64, and on arm64 it would
// install the wrong binary.
func TestChooseReleaseAsset_ArchMatchingIsTokenBoundary(t *testing.T) {
	if !hasAnyToken("tool-linux64.tar.gz", releaseArchTokens["amd64"]) {
		t.Error("linux64 is a legitimate amd64 spelling and should match as a token")
	}
	if hasAnyToken("tool-linux-aarch64.tar.gz", releaseArchTokens["amd64"]) {
		t.Error("an aarch64 asset matched the amd64 token set")
	}

	// The discriminating cases, all from the real corpus. Each contains an
	// architecture token as a SUBSTRING while naming a different platform,
	// and the OS filter cannot catch them either: in "winx64" the token
	// "win" is followed by a letter rather than a separator, and the same
	// is true of "osx" in "osx64". So a substring test would select a
	// Windows or macOS build as this host's amd64 asset.
	for _, foreign := range []string{
		"cf8-cli_8.18.4_winx64.zip", // cf
		"codeql-osx64.zip",          // codeql
		"neko-2.4.1-osx64.tar.gz",   // neko
	} {
		if hasAnyToken(foreign, releaseArchTokens["amd64"]) {
			t.Errorf("%q matched the amd64 token set; x64 appears only as a substring", foreign)
		}
	}
	// And a release of nothing but those must fail rather than install one.
	if _, err := chooseReleaseAsset([]string{"codeql-osx64.zip", "cf8-cli_8.18.4_winx64.zip"}, "codeql", "amd64"); err == nil {
		t.Error("a release of only macOS and Windows assets resolved on linux/amd64")
	}

	assets := []string{"tool-linux-x86_64.tar.gz", "tool-linux-aarch64.tar.gz"}
	for arch, want := range map[string]string{
		"amd64": "tool-linux-x86_64.tar.gz",
		"arm64": "tool-linux-aarch64.tar.gz",
	} {
		got, err := chooseReleaseAsset(assets, "tool", arch)
		if err != nil {
			t.Fatalf("linux/%s: %v", arch, err)
		}
		if got.Asset != want {
			t.Errorf("linux/%s: chose %q, want %q", arch, got.Asset, want)
		}
	}

	// The other direction: an ordinary word containing "arm" must not read
	// as an ARM asset, or a legitimate amd64 build gets refused.
	if hasAnyToken("alarm-tool-linux-x86_64.tar.gz", releaseForeignArch["amd64"]) {
		t.Error("the word alarm matched an ARM token")
	}
}

// TestChooseReleaseAsset_RejectsWhatCannotBePinned covers the moving-name
// rule. rustfs publishes rustfs-linux-x86_64-latest.zip, whose bytes
// change under a fixed name: pinning a version to it records a version
// while the content moves, so an update is invisible and a reinstall
// fetches something else.
func TestChooseReleaseAsset_RejectsWhatCannotBePinned(t *testing.T) {
	moving := []string{"rustfs-linux-x86_64-latest.zip", "rustfs-linux-aarch64-latest.zip"}
	if _, err := chooseReleaseAsset(moving, "rustfs", "amd64"); err == nil {
		t.Error("a release of only moving-name assets was accepted")
	}
	// A pinned sibling beside a moving one is still installable.
	mixed := append([]string{"rustfs-linux-x86_64-v1.2.3.zip"}, moving...)
	got, err := chooseReleaseAsset(mixed, "rustfs", "amd64")
	if err != nil {
		t.Fatalf("a pinned asset beside moving ones was refused: %v", err)
	}
	if got.Asset != "rustfs-linux-x86_64-v1.2.3.zip" {
		t.Errorf("chose %q, want the pinned asset", got.Asset)
	}
}

// TestChooseReleaseAsset_PrefersTheToolOverThingsShippedBeside is the
// tie-break regression. Shortest-name alone was measured picking a
// PKCS#11 library over the infisical CLI and restatectl over restate-cli.
func TestChooseReleaseAsset_PrefersTheToolOverThingsShippedBeside(t *testing.T) {
	cases := []struct {
		tool   string
		assets []string
		want   string
	}{
		{
			tool: "infisical",
			assets: []string{
				"infisical_1.2.3_linux_amd64.tar.gz",
				"cli_1.2.3_linux_amd64.tar.gz",
			},
			want: "infisical_1.2.3_linux_amd64.tar.gz",
		},
		{
			tool: "restate",
			assets: []string{
				"restatectl-x86_64-unknown-linux-musl.tar.xz",
				"restate-cli-x86_64-unknown-linux-musl.tar.xz",
			},
			want: "restate-cli-x86_64-unknown-linux-musl.tar.xz",
		},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			got, err := chooseReleaseAsset(tc.assets, tc.tool, "amd64")
			if err != nil {
				t.Fatal(err)
			}
			if got.Asset != tc.want {
				t.Errorf("chose %q, want %q", got.Asset, tc.want)
			}
		})
	}
}

// TestChooseReleaseAsset_TieBreakIgnoresListingOrder pins the last two
// tie-breaks, shorter name then lexical order, as independent of the order
// the forge lists assets in: the listing order is upload order, so a choice
// that followed it would change between two releases of the same tool.
func TestChooseReleaseAsset_TieBreakIgnoresListingOrder(t *testing.T) {
	cases := map[string]struct {
		assets []string
		want   string
	}{
		"the shorter name wins an equal score": {
			assets: []string{"foo-linux-amd64-full.tar.gz", "foo-linux-amd64.tar.gz"},
			want:   "foo-linux-amd64.tar.gz",
		},
		"equal lengths break lexically": {
			assets: []string{"foo-y-linux-amd64.tar.gz", "foo-x-linux-amd64.tar.gz"},
			want:   "foo-x-linux-amd64.tar.gz",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			reversed := slices.Clone(tc.assets)
			slices.Reverse(reversed)
			for _, assets := range [][]string{tc.assets, reversed} {
				got, err := chooseReleaseAsset(assets, "foo", "amd64")
				if err != nil {
					t.Fatalf("chooseReleaseAsset(%v) = %v", assets, err)
				}
				if got.Asset != tc.want {
					t.Errorf("chooseReleaseAsset(%v) chose %q, want %q", assets, got.Asset, tc.want)
				}
			}
		})
	}
}

// TestReleaseHints_IsZero pins the predicate the catalog compiler uses to
// omit an empty hints object: any single field set must keep it.
func TestReleaseHints_IsZero(t *testing.T) {
	cases := map[string]struct {
		hints *ReleaseHints
		want  bool
	}{
		"nil":            {hints: nil, want: true},
		"no field set":   {hints: &ReleaseHints{}, want: true},
		"matching set":   {hints: &ReleaseHints{Matching: "linux"}, want: false},
		"bin set":        {hints: &ReleaseHints{Bin: "solc"}, want: false},
		"bin path set":   {hints: &ReleaseHints{BinPath: "kotlinc/bin"}, want: false},
		"bins non-empty": {hints: &ReleaseHints{Bins: []string{"q"}}, want: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := tc.hints.IsZero(); got != tc.want {
				t.Errorf("(%+v).IsZero() = %v, want %v", tc.hints, got, tc.want)
			}
		})
	}
}

// TestChooseReleaseAsset_PrefersGnuOverMusl pins the libc preference.
// Both consumer images are glibc, and no upstream prefers musl; an
// earlier draft did, on no evidence.
func TestChooseReleaseAsset_PrefersGnuOverMusl(t *testing.T) {
	assets := []string{
		"tool-x86_64-unknown-linux-musl.tar.gz",
		"tool-x86_64-unknown-linux-gnu.tar.gz",
	}
	got, err := chooseReleaseAsset(assets, "tool", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Asset, "gnu") {
		t.Errorf("chose %q, want the gnu build", got.Asset)
	}
	// musl alone is still installable.
	only := []string{"tool-x86_64-unknown-linux-musl.tar.gz"}
	if got, err := chooseReleaseAsset(only, "tool", "amd64"); err != nil || !strings.Contains(got.Asset, "musl") {
		t.Errorf("a musl-only release was refused: %q, %v", got.Asset, err)
	}
}

// TestReleaseInstallableShape covers the allow-list. Every rejected suffix
// below appears in the real corpus, which is why a deny-list was the wrong
// instrument: the supply-chain metadata formats keep arriving.
func TestReleaseInstallableShape(t *testing.T) {
	ok := []string{
		"tool-linux-amd64.tar.gz", "tool.tgz", "tool.tar.xz", "tool.zip",
		"yt-dlp", "docker-compose-linux-x86_64",
	}
	for _, a := range ok {
		if !releaseInstallableShape(a) {
			t.Errorf("releaseInstallableShape(%q) = false, want true", a)
		}
	}
	notOK := []string{
		"checksums.txt", "tool.sha256", "tool.sig", "tool.asc", "tool.minisig",
		"tool.deb", "tool.rpm", "tool.apk", "tool.msi", "tool.dmg", "tool.pkg",
		"tool.sbom.json", "tool.provenance.json", "tool.sigstore.json",
		"tool.intoto.jsonl", "tool.spdx.json", "tool.pem", "tool.AppImage",
	}
	for _, a := range notOK {
		if releaseInstallableShape(a) {
			t.Errorf("releaseInstallableShape(%q) = true, want false", a)
		}
	}
}

// TestReleaseChecksumFor covers both digest shapes and the honest absence
// of one. Measured over the corpus, a manifest covers 38 of 144
// repositories and per-asset siblings add 22, so most releases publish
// nothing to verify against and the row has to say so.
func TestReleaseChecksumFor(t *testing.T) {
	cases := []struct {
		name     string
		assets   []string
		chosen   string
		wantName string
	}{
		{
			name:     "per-asset sibling wins",
			assets:   []string{"tool-linux.tar.gz", "tool-linux.tar.gz.sha256", "checksums.txt"},
			chosen:   "tool-linux.tar.gz",
			wantName: "tool-linux.tar.gz.sha256",
		},
		{
			name:     "manifest",
			assets:   []string{"tool-linux.tar.gz", "checksums.txt"},
			chosen:   "tool-linux.tar.gz",
			wantName: "checksums.txt",
		},
		{
			name:     "goreleaser versioned manifest",
			assets:   []string{"cli_0.43.125_linux_amd64.tar.gz", "cli_0.43.125_checksums.txt"},
			chosen:   "cli_0.43.125_linux_amd64.tar.gz",
			wantName: "cli_0.43.125_checksums.txt",
		},
		{
			name:     "nothing to verify against",
			assets:   []string{"tool-linux.tar.gz", "tool.sbom.json"},
			chosen:   "tool-linux.tar.gz",
			wantName: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if name := releaseChecksumFor(tc.assets, tc.chosen); name != tc.wantName {
				t.Errorf("checksum asset = %q, want %q", name, tc.wantName)
			}
		})
	}
}

// TestChooseReleaseAsset_FailsWithTheFileCount covers the failure message:
// asset names are the forge's text, so it counts the files, and the release
// page lists them.
func TestChooseReleaseAsset_FailsWithTheFileCount(t *testing.T) {
	_, err := chooseReleaseAsset([]string{"tool.deb", "tool.rpm"}, "tool", "amd64")
	if err == nil || err.Error() != "no installable asset among 2 files" {
		t.Errorf("chooseReleaseAsset = %v, want the files counted", err)
	}
	if _, err := chooseReleaseAsset(nil, "tool", "amd64"); err == nil {
		t.Error("an empty release was accepted")
	}
}

// TestParseReleaseRef covers the source form. The host is required rather
// than defaulted to github, and that is deliberate: a gitlab source that
// lost its host would resolve against a github repository of the same
// name, so the failure would be a WRONG install rather than an error. The
// path is one its forge takes: an owner and a name on GitHub, a group path
// GitLab takes and a name on GitLab.
func TestParseReleaseRef(t *testing.T) {
	deepest := strings.Repeat("g/", 20) + "p"
	ok := map[string]releaseRef{
		"github/cli/cli":                 {Host: "github", Path: "cli/cli"},
		"gitlab/gitlab-org/cli":          {Host: "gitlab", Path: "gitlab-org/cli"},
		"github/docker/compose":          {Host: "github", Path: "docker/compose"},
		"gitlab/gitlab-org/security/cli": {Host: "gitlab", Path: "gitlab-org/security/cli"},
		"gitlab/" + deepest:              {Host: "gitlab", Path: deepest},
	}
	for ref, want := range ok {
		got, err := parseReleaseRef(ref)
		if err != nil {
			t.Errorf("parseReleaseRef(%q) = %v", ref, err)
			continue
		}
		if got != want {
			t.Errorf("parseReleaseRef(%q) = %+v, want %+v", ref, got, want)
		}
	}
	for _, bad := range []string{
		"cli/cli",             // no host: would silently mean github
		"bitbucket/owner/rep", // unknown host
		"github/cli",          // no repo
		"github//cli",         // no owner
		"github/cli/cli/extra",
		"gitlab/group",
		"gitlab/group//project",
		"gitlab/group/project/",
		"gitlab/group/../project",
		"gitlab/group/-sub/project",
		"gitlab/group/su b/project",
		"gitlab/g/" + deepest, // deeper than forgeapi's GitLab path rule goes
		"github",
		"",
	} {
		if _, err := parseReleaseRef(bad); err == nil {
			t.Errorf("parseReleaseRef(%q) was accepted", bad)
		}
	}
}

// TestReleaseDownloadURL pins the per-forge asset URL shapes, with a GitLab
// group path kept as path segments, and the version and asset escaped.
func TestReleaseDownloadURL(t *testing.T) {
	cases := []struct{ host, path, version, asset, want string }{
		{"github", "docker/compose", "v5.5.0", "docker-compose-linux-x86_64", "https://github.com/docker/compose/releases/download/v5.5.0/docker-compose-linux-x86_64"},
		{"gitlab", "gitlab-org/cli", "v1.2.3", "glab_1.2.3_linux_amd64.tar.gz", "https://gitlab.com/gitlab-org/cli/-/releases/v1.2.3/downloads/glab_1.2.3_linux_amd64.tar.gz"},
		{"gitlab", "group/sub/project", "v1.0.0", "p.tar.gz", "https://gitlab.com/group/sub/project/-/releases/v1.0.0/downloads/p.tar.gz"},
		{"github", "o/r", "tool/v1", "r 1?.tar.gz#x", "https://github.com/o/r/releases/download/tool%2Fv1/r%201%3F.tar.gz%23x"},
	}
	for _, tc := range cases {
		if got := releaseDownloadURL(releaseRef{Host: tc.host, Path: tc.path}, tc.version, tc.asset); got != tc.want {
			t.Errorf("releaseDownloadURL(%s/%s, %q, %q) = %q, want %q", tc.host, tc.path, tc.version, tc.asset, got, tc.want)
		}
	}
}

// TestReleaseFiles covers what gets published on PATH and where each
// executable is found inside an artifact. The default is the tool's own
// name; the registry's binary list replaces it, because a registry label
// is not always the name the tool is invoked by (`qdns` ships `q`).
func TestReleaseFiles(t *testing.T) {
	cases := []struct {
		name  string
		tool  string
		hints *ReleaseHints
		want  []AquaFile
	}{
		{name: "no hints", tool: "ripgrep", want: []AquaFile{{Name: "ripgrep"}}},
		{
			name: "bin names a different file", tool: "solidity",
			hints: &ReleaseHints{Bin: "solc"},
			want:  []AquaFile{{Name: "solidity", Src: "solc"}},
		},
		{
			name: "bin_path is a directory", tool: "kotlin",
			hints: &ReleaseHints{BinPath: "kotlinc/bin"},
			want:  []AquaFile{{Name: "kotlin", Src: "kotlinc/bin/kotlin"}},
		},
		{
			name: "bin_path plus bin", tool: "helm-diff",
			hints: &ReleaseHints{Bin: "diff", BinPath: "diff/bin"},
			want:  []AquaFile{{Name: "helm-diff", Src: "diff/bin/diff"}},
		},
		// The registry's own name for the tool is a label, not the
		// executable: publishing `qdns` would put a name on PATH that no
		// documentation for natesales/q mentions.
		{
			name: "bins replaces the tool name", tool: "qdns",
			hints: &ReleaseHints{Bins: []string{"q"}},
			want:  []AquaFile{{Name: "q"}},
		},
		{
			name: "bins publishes every executable", tool: "unison",
			hints: &ReleaseHints{Bins: []string{"ucm", "unison"}},
			want:  []AquaFile{{Name: "ucm"}, {Name: "unison"}},
		},
		// Bin describes the TOOL's executable, so it is scoped to the entry
		// carrying the tool's name — and when the published set does not
		// contain that name, as here, it never applies at all. solidity is
		// the real case: the registry names both, and the file the archive
		// holds is simply `solc`.
		{
			name: "bin does not reach a published sibling", tool: "solidity",
			hints: &ReleaseHints{Bins: []string{"solc"}, Bin: "solc"},
			want:  []AquaFile{{Name: "solc"}},
		},
		{
			name: "bin_path prefixes every executable", tool: "kotlin",
			hints: &ReleaseHints{Bins: []string{"kotlin", "kotlinc"}, BinPath: "kotlinc/bin"},
			want: []AquaFile{
				{Name: "kotlin", Src: "kotlinc/bin/kotlin"},
				{Name: "kotlinc", Src: "kotlinc/bin/kotlinc"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := releaseFiles(tc.tool, tc.hints)
			if !slices.Equal(got, tc.want) {
				t.Errorf("releaseFiles(%q, %+v) = %+v, want %+v", tc.tool, tc.hints, got, tc.want)
			}
		})
	}
}

// TestChooseReleaseAssetWithHints covers the one selection hint. The
// restate repository publishes restate-server, restate-cli and restatectl,
// which are three separate tools in the registry, and no file-name
// heuristic can attribute those assets: only the registry knows.
func TestChooseReleaseAssetWithHints(t *testing.T) {
	assets := []string{
		"restate-server-x86_64-unknown-linux-musl.tar.xz",
		"restate-cli-x86_64-unknown-linux-musl.tar.xz",
		"restatectl-x86_64-unknown-linux-musl.tar.xz",
	}
	cases := map[string]struct {
		tool  string
		match string
		want  string
	}{
		"server": {tool: "restate-server", match: "restate-server", want: "restate-server-x86_64-unknown-linux-musl.tar.xz"},
		"cli":    {tool: "restate", match: "restate-cli", want: "restate-cli-x86_64-unknown-linux-musl.tar.xz"},
		"ctl":    {tool: "restatectl", match: "restatectl", want: "restatectl-x86_64-unknown-linux-musl.tar.xz"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := chooseReleaseAssetWithHints(assets, tc.tool, "amd64", &ReleaseHints{Matching: tc.match})
			if err != nil {
				t.Fatal(err)
			}
			if got.Asset != tc.want {
				t.Errorf("chose %q, want %q", got.Asset, tc.want)
			}
		})
	}

	// A hint that matches nothing is ignored rather than fatal: the
	// registry and the release move independently, and a hint that stopped
	// matching is exactly the case the heuristic exists for.
	got, err := chooseReleaseAssetWithHints(assets, "restate", "amd64", &ReleaseHints{Matching: "no-such-thing"})
	if err != nil {
		t.Fatalf("a stale hint made the install fail: %v", err)
	}
	if got.Asset == "" {
		t.Error("a stale hint produced no choice")
	}
	// And nil hints behave exactly as the bare matcher.
	bare, _ := chooseReleaseAsset(assets, "restate", "amd64")
	withNil, _ := chooseReleaseAssetWithHints(assets, "restate", "amd64", nil)
	if bare.Asset != withNil.Asset {
		t.Errorf("nil hints changed the choice: %q vs %q", withNil.Asset, bare.Asset)
	}
}

// TestReleaseSpec_DiscoveredChecksumIsNotDeclared covers a distinction the
// install path depends on. ChecksumDeclared means "upstream promises a
// checksum", and its contract is that failing to obtain one must REFUSE
// the install. Here the digest source was discovered by looking at the
// asset list, so nobody promised anything: setting the flag would turn
// every upstream that drops its checksums file into a hard install failure
// for a tool that worked yesterday.
func TestReleaseSpec_DiscoveredChecksumIsNotDeclared(t *testing.T) {
	rr := releaseRef{Host: "github", Path: "docker/compose"}

	withSums := []string{"docker-compose-linux-x86_64", "checksums.txt"}
	spec, err := releaseSpec(rr, "docker-compose", "v5.5.0", withSums, nil)
	if err != nil {
		t.Fatal(err)
	}
	if spec.ChecksumURL == "" {
		t.Error("a release publishing checksums.txt produced no checksum URL")
	}
	if spec.ChecksumDeclared {
		t.Error("a DISCOVERED checksum was recorded as declared; losing it would then refuse the install")
	}
	if spec.ChecksumAlg != "sha256" {
		t.Errorf("ChecksumAlg = %q, want sha256", spec.ChecksumAlg)
	}

	withoutSums := []string{"docker-compose-linux-x86_64"}
	spec, err = releaseSpec(rr, "docker-compose", "v5.5.0", withoutSums, nil)
	if err != nil {
		t.Fatal(err)
	}
	if spec.ChecksumURL != "" || spec.ChecksumDeclared {
		t.Errorf("a release with no digest source produced %+v", spec)
	}
}

// TestSearchInstallTree covers the fallback that makes a nested release
// archive installable. A release publishes no manifest of its contents, so
// the declared path is a guess and upstream's build decides whether it is
// right: pandoc ships its binary at pandoc-<version>/bin/pandoc, and
// before the search that was a hard install failure for the whole tool.
//
// The ranking has to be a TOTAL order. An install that resolves to a
// different file on a re-run is worse than one that fails, because the
// second is reported and the first is not.
func TestSearchInstallTree(t *testing.T) {
	hostArch := map[string]string{goarchAMD64: "x86_64", goarchARM64: "aarch64"}[runtime.GOARCH]
	cases := []struct {
		name    string
		files   []string
		plain   []string
		guess   string
		base    string
		want    string
		wantErr bool
	}{
		{
			name:  "the guess is where the file is",
			files: []string{"pandoc"},
			guess: "pandoc", base: "pandoc", want: "pandoc",
		},
		{
			name:  "nested under the archive top directory",
			files: []string{"pandoc-3.10.2/bin/pandoc", "pandoc-3.10.2/share/data.txt"},
			guess: "pandoc", base: "pandoc", want: "pandoc-3.10.2/bin/pandoc",
		},
		// Shallowest wins: a binary sits above its resources, never below
		// them, so a deeper same-named file is a bundled copy. The guess
		// is absent here, or the search would return it without ranking
		// anything.
		{
			name:  "the shallowest match wins",
			files: []string{"extras/nested/q", "dist/q"},
			guess: "q", base: "q", want: "dist/q",
		},
		// arch/ sorts before bin/, so this case fails if the bin rank is
		// dropped and lexicographic order decides.
		{
			name:  "a bin parent breaks a depth tie",
			files: []string{"arch/tool", "bin/tool"},
			guess: "tool", base: "tool", want: "bin/tool",
		},
		// An archive carrying both platforms must not resolve to the
		// darwin build on linux.
		{
			name:  "a foreign-OS path loses to a native one",
			files: []string{"darwin-amd64/tool", "linux-amd64/tool"},
			guess: "tool", base: "tool", want: "linux-amd64/tool",
		},
		// broot's one zip holds a folder for each target. The shallowest here
		// is no host's of ours, so each host's case needs the filter.
		{
			name: "a foreign-architecture path loses to the host's",
			files: []string{
				"armv7-unknown-linux-gnueabihf/tool",
				"64/aarch64-linux-android/tool", "64/aarch64-unknown-linux-gnu/tool",
				"64/x86_64-unknown-linux-gnu/tool", "64/x86_64-unknown-linux-musl/tool",
			},
			guess: "tool", base: "tool", want: map[string]string{
				goarchAMD64: "64/x86_64-unknown-linux-gnu/tool",
				goarchARM64: "64/aarch64-unknown-linux-gnu/tool",
			}[runtime.GOARCH],
		},
		{
			name:  "a foreign-architecture path still wins when it is all there is",
			files: []string{"riscv64/tool"},
			guess: "tool", base: "tool", want: "riscv64/tool",
		},
		// But it must not lose the ONLY candidate either: the filter
		// narrows when it can and abstains when it cannot.
		{
			name:  "a foreign-OS path still wins when it is all there is",
			files: []string{"macos/tool"},
			guess: "tool", base: "tool", want: "macos/tool",
		},
		// A directory can carry the tool's name (pandoc ships a
		// share/pandoc data tree), and here it is the SHALLOWER of the
		// two, so accepting one would win the ranking outright.
		{
			name:  "a directory of the right name is not the executable",
			files: []string{"pandoc/data.txt", "sub/pandoc"},
			guess: "pandoc", base: "pandoc", want: "sub/pandoc",
		},
		{
			name:  "nothing named that was extracted",
			plain: []string{"README.md", "LICENSE"},
			guess: "yr", base: "yr", wantErr: true,
		},
		// SwiftFormat's linux zip holds one file, `swiftformat_linux`, named
		// after the ASSET rather than the tool. One executable is no
		// ambiguity to resolve, so it is taken.
		{
			name:  "the artifact's only executable is taken",
			files: []string{"swiftformat_linux"}, plain: []string{"README.md"},
			guess: "swiftformat", base: "swiftformat", want: "swiftformat_linux",
		},
		// The Odin language server's zip: two programs, each named with the
		// platform it is built for.
		{
			name:  "a program named with the host's platform is taken",
			files: []string{"ols-" + hostArch + "-unknown-linux-gnu", "odinfmt-" + hostArch + "-unknown-linux-gnu"},
			guess: "ols", base: "ols", want: "ols-" + hostArch + "-unknown-linux-gnu",
		},
		{
			name:  "a longer name is another program",
			files: []string{"tool-config-linux-" + hostArch, "tool-linux-" + hostArch, "tool-linux-" + hostArch + "-config"},
			guess: "tool", base: "tool", want: "tool-linux-" + hostArch,
		},
		{
			name: "no program of that name for this host abstains",
			files: []string{
				"other", "tool-linux-config", "tool-linuxes", "toolbox-linux", "tool-static",
				"tool-linux-ppc64", "tool-" + hostArch + "-pc-windows-msvc.exe", "darwin/tool-" + hostArch,
			},
			guess: "tool", base: "tool", wantErr: true,
		},
		// Two and it abstains: guessing which of several binaries the
		// caller meant is how the wrong tool ends up on PATH.
		{
			name:  "two executables and neither named right abstains",
			files: []string{"tool-a", "tool-b"},
			guess: "tool", base: "tool", wantErr: true,
		},
		// A non-executable of the right shape is not a program, and the
		// modes are upstream's own statement: extraction keeps execute bits.
		{
			name:  "a non-executable file is not the artifact's executable",
			plain: []string{"data.bin"},
			guess: "tool", base: "tool", wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			write := func(f string, mode os.FileMode) {
				p := filepath.Join(root, f)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatalf("Setup: %v", err)
				}
				if err := os.WriteFile(p, []byte("x"), mode); err != nil {
					t.Fatalf("Setup: %v", err)
				}
			}
			// The execute bit is data here, not decoration: the fallback for
			// an unnamed binary reads it.
			for _, f := range tc.files {
				write(f, 0o755)
			}
			for _, f := range tc.plain {
				write(f, 0o644)
			}
			got, err := searchInstallTree(root, filepath.Join(root, tc.guess), tc.base)
			if (err != nil) != tc.wantErr {
				t.Fatalf("searchInstallTree(%v, %q) error = %v, wantErr %v",
					tc.files, tc.base, err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if want := filepath.Join(root, tc.want); got != want {
				t.Errorf("searchInstallTree(%v, %q) = %q, want %q", tc.files, tc.base, got, want)
			}
		})
	}
}

// TestChooseReleaseAsset_PrefersAnAssetNamingThisOS covers the narrowing
// that sits between foreign-OS rejection and the tie-break. Rejection
// removes the assets naming somebody ELSE's OS and leaves both the ones
// naming linux and the ones naming nothing; between those, a name that
// says linux is a build for linux, while a name that says nothing may be
// the sources.
func TestChooseReleaseAsset_PrefersAnAssetNamingThisOS(t *testing.T) {
	cases := map[string]struct {
		assets []string
		tool   string
		hints  *ReleaseHints
		// goarch is the host architecture the choice is made for. Empty
		// means amd64, so only a case that is ABOUT the other arch says so.
		goarch string
		want   string
	}{
		// ethereum/solidity publishes the compiler beside a source
		// archive, and it is the SOURCE whose stem matches the tool name,
		// so name affinity alone picks the tarball.
		"a source archive loses to a linux build": {
			assets: []string{"solc-macos", "solc-static-linux", "solc-windows.exe", "solidity_0.8.36.tar.gz"},
			tool:   "solidity", hints: &ReleaseHints{Bins: []string{"solc"}, Bin: "solc"},
			want: "solc-static-linux",
		},
		// nicklockwood/SwiftFormat's undecorated zip is the macOS build.
		"an undecorated archive loses to a linux one": {
			assets: []string{"swiftformat.zip", "swiftformat_linux.zip"},
			tool:   "swiftformat", want: "swiftformat_linux.zip",
		},
		// yt-dlp's bare `yt-dlp` is a Python zipapp; `yt-dlp_linux` is the
		// standalone binary, which is what a container without python3
		// needs.
		"a standalone linux binary beats an interpreter bundle": {
			assets: []string{"yt-dlp", "yt-dlp.exe", "yt-dlp.tar.gz", "yt-dlp_linux", "yt-dlp_macos"},
			tool:   "yt-dlp", want: "yt-dlp_linux",
		},
		// The preference ABSTAINS when nothing names the OS, which is the
		// common case: most releases name the platform in the architecture
		// token alone.
		"abstains when no asset names an OS": {
			assets: []string{"ripgrep-14.1.1-x86_64.tar.gz"},
			tool:   "ripgrep", want: "ripgrep-14.1.1-x86_64.tar.gz",
		},
		// gnu-over-musl runs FIRST, so the OS preference must not reverse
		// it: facebook/dotslash's musl build is the only one naming linux.
		"gnu wins before the OS preference is consulted": {
			assets: []string{"dotslash-linux-musl.x86_64.tar.gz", "dotslash-ubuntu-22.04.x86_64.tar.gz"},
			tool:   "dotslash", want: "dotslash-ubuntu-22.04.x86_64.tar.gz",
		},
		// The same entry point on the OTHER host architecture, because the
		// hints path reaches foreign-arch rejection before any preference
		// runs and BurntSushi/ripgrep ships one build per arch. Without a
		// case here the whole hints table asserted amd64 only.
		"foreign-arch rejection decides on arm64": {
			assets: []string{
				"ripgrep-14.1.1-x86_64-unknown-linux-musl.tar.gz",
				"ripgrep-14.1.1-aarch64-unknown-linux-gnu.tar.gz",
			},
			tool: "ripgrep", goarch: "arm64",
			want: "ripgrep-14.1.1-aarch64-unknown-linux-gnu.tar.gz",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			goarch := cmp.Or(tc.goarch, "amd64")
			got, err := chooseReleaseAssetWithHints(tc.assets, tc.tool, goarch, tc.hints)
			if err != nil {
				t.Fatalf("chooseReleaseAssetWithHints(%v, %q, %q) = %v", tc.assets, tc.tool, goarch, err)
			}
			if got.Asset != tc.want {
				t.Errorf("chooseReleaseAssetWithHints(%v, %q, %q) chose %q, want %q",
					tc.assets, tc.tool, goarch, got.Asset, tc.want)
			}
		})
	}
}

// TestChooseReleaseAsset_ScoresThePublishedBinaryNames covers the second
// half of name affinity. A registry name is a catalog label, and the asset
// is named after what upstream BUILT, so an asset can match one, the other
// or both — and when the two disagree the label wins, or a repository
// publishing several binaries hands over the wrong one.
func TestChooseReleaseAsset_ScoresThePublishedBinaryNames(t *testing.T) {
	cases := map[string]struct {
		assets []string
		tool   string
		hints  *ReleaseHints
		// goarch is the host architecture the choice is made for. Empty
		// means amd64, so only a case that is ABOUT the other arch says so.
		goarch string
		want   string
	}{
		// rancher/k3k publishes the CLI beside the server. Both score 3,
		// one on the label and one on the executable name.
		"the registry label outranks the executable name": {
			assets: []string{"k3k-linux-amd64", "k3kcli-linux-amd64"},
			tool:   "k3kcli", hints: &ReleaseHints{Bins: []string{"k3k"}, Bin: "k3k"},
			want: "k3kcli-linux-amd64",
		},
		// transifex/cli names its asset after the binary, so the label has
		// nothing to match and the executable name has to carry it.
		"the executable name carries it when the label matches nothing": {
			assets: []string{"tx-linux-amd64.tar.gz", "docs.tar.gz"},
			tool:   "transifex", hints: &ReleaseHints{Bins: []string{"tx"}},
			want: "tx-linux-amd64.tar.gz",
		},
		// And the other direction in the same corpus: babashka's binary is
		// `bb` while its asset is named after the tool.
		"the label carries it when the executable name matches nothing": {
			assets: []string{"babashka-1.13.219-linux-amd64.tar.gz", "bb-static.tar.gz"},
			tool:   "babashka", hints: &ReleaseHints{Bins: []string{"bb"}},
			want: "babashka-1.13.219-linux-amd64.tar.gz",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			goarch := cmp.Or(tc.goarch, "amd64")
			got, err := chooseReleaseAssetWithHints(tc.assets, tc.tool, goarch, tc.hints)
			if err != nil {
				t.Fatalf("chooseReleaseAssetWithHints(%v, %q, %q) = %v", tc.assets, tc.tool, goarch, err)
			}
			if got.Asset != tc.want {
				t.Errorf("chooseReleaseAssetWithHints(%v, %q, %q) chose %q, want %q",
					tc.assets, tc.tool, goarch, got.Asset, tc.want)
			}
		})
	}
}

// TestReleaseArchTokens_UnknownSpellingIsNotNeutral pins the reason the
// foreign-architecture list has a long tail. An unrecognised spelling
// leaves an asset NEUTRAL rather than rejected, and a neutral asset wins
// whenever nothing matches the host outright — so a gap in the list is not
// a missed rejection, it is a wrong install.
func TestReleaseArchTokens_UnknownSpellingIsNotNeutral(t *testing.T) {
	// protobuf-javascript's own release tooling writes aarch_64 and
	// x86_32. Before aarch_64 was a known arm64 spelling, an arm64 host
	// matched nothing, fell through to the neutral set and took the 32-bit
	// x86 build.
	assets := []string{
		"protobuf-javascript-4.0.2-linux-aarch_64.zip",
		"protobuf-javascript-4.0.2-linux-x86_32.zip",
		"protobuf-javascript-4.0.2-linux-x86_64.zip",
		"protobuf-javascript-4.0.2.tar.gz",
	}
	for arch, want := range map[string]string{
		"amd64": "protobuf-javascript-4.0.2-linux-x86_64.zip",
		"arm64": "protobuf-javascript-4.0.2-linux-aarch_64.zip",
	} {
		t.Run(arch, func(t *testing.T) {
			got, err := chooseReleaseAsset(assets, "protoc-gen-js", arch)
			if err != nil {
				t.Fatalf("chooseReleaseAsset(protoc-gen-js, %s) = %v", arch, err)
			}
			if got.Asset != want {
				t.Errorf("chooseReleaseAsset(protoc-gen-js, %s) chose %q, want %q", arch, got.Asset, want)
			}
		})
	}

	// A 32-bit ARM build is not a substitute for arm64: elm publishes
	// exactly one linux ARM asset and it is the 32-bit one, so arm64 has
	// nothing to install and must say so.
	elm := []string{"elm-0.19.2-linux-arm.gz", "elm-0.19.2-linux-x64.gz", "elm-0.19.2-mac-arm.gz"}
	if got, err := chooseReleaseAsset(elm, "elm", "arm64"); err == nil {
		t.Errorf("chooseReleaseAsset(elm, arm64) chose %q, want a refusal: linux-arm is 32-bit", got.Asset)
	}
	if got, err := chooseReleaseAsset(elm, "elm", "amd64"); err != nil || got.Asset != "elm-0.19.2-linux-x64.gz" {
		t.Errorf("chooseReleaseAsset(elm, amd64) = %q, %v, want elm-0.19.2-linux-x64.gz", got.Asset, err)
	}
}
