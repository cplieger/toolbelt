package toolbelt

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"runtime"
	"strings"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/toolbelt/v3/internal/unpack"
)

// The release source's install path. Selection is release.go's job;
// this file turns a chosen asset into the same InstallSpec the aqua
// path consumes, so download/verify/extract/link is the code that
// already installs 648 tools rather than a second implementation.
//
// Source form: "release:<host>/<path>", path the repository's path on its
// forge. The host is part of the source rather than inferred, so a source
// string says where it points without a lookup table.

// releaseHostGitHub and releaseHostGitLab are the forges a release source
// can name.
const (
	releaseHostGitHub = "github"
	releaseHostGitLab = "gitlab"
)

// releaseRef is a parsed release source.
type releaseRef struct {
	Host string
	// Path is the repository's path on its forge, checked by parseReleaseRef
	// or, at a move's new home, by forgeapi.RepoAt, so each of its segments
	// is one url.PathEscape leaves as it is.
	Path string
}

// errReleaseRef refuses a release source whose path its forge does not take.
var errReleaseRef = errors.New("release source must be release:github/<owner>/<repo> or release:gitlab/<group path>/<project>, each part letters, digits, '.', '-' or '_'")

// parseReleaseRef reads a release source such as "github/cli/cli": a host,
// and a path both forgeapi's selector rule for that forge and validRepoRef
// take, an owner and a name on GitHub, a group path and a name on GitLab.
//
// The host is required. An earlier shape defaulted it to github, which
// reads as convenience and is a trap: a gitlab source that lost its host
// would resolve against a github repository of the same name, and the
// failure would be a wrong install rather than an error.
func parseReleaseRef(ref string) (releaseRef, error) {
	host, repo, _ := strings.Cut(ref, "/")
	family := forgeapi.FamilyGitHub
	switch host {
	case releaseHostGitHub:
	case releaseHostGitLab:
		family = forgeapi.FamilyGitLab
	default:
		return releaseRef{}, fmt.Errorf("unknown release host, want %s or %s", releaseHostGitHub, releaseHostGitLab)
	}
	if forgeapi.ValidateSelector(family, repo) != nil || !validRepoRef(repo, 2) {
		return releaseRef{}, errReleaseRef
	}
	return releaseRef{Host: host, Path: repo}, nil
}

// installRelease installs one tool from a forge release.
//
// Lists the release's assets, asks the matcher which one to take, then
// hands the result to the aqua path's machinery as an InstallSpec —
// nothing about downloading, verifying or extracting is reimplemented.
func (in *installer) installRelease(ctx context.Context, name, ref, version string, hints *ReleaseHints) (bins []string, checksum string, err error) {
	rr, err := parseReleaseRef(ref)
	if err != nil {
		return nil, "", err
	}
	rel, home, err := in.readRelease(ctx, rr, version)
	if err != nil {
		return nil, "", err
	}
	spec, err := releaseSpec(home, name, version, assetNames(&rel), hints)
	if err != nil {
		return nil, "", err
	}
	spec.release = &rel
	return in.installFromSpec(ctx, name, version, spec)
}

// releaseSpec resolves the asset and builds the InstallSpec for it.
func releaseSpec(rr releaseRef, name, version string, assets []string, hints *ReleaseHints) (*InstallSpec, error) {
	choice, err := chooseReleaseAssetWithHints(assets, name, runtime.GOARCH, hints)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", name, version, err)
	}
	_, format := unpack.FormatOf(choice.Asset)
	spec := &InstallSpec{
		URL:    releaseDownloadURL(rr, version, choice.Asset),
		Format: format,
		Files:  releaseFiles(name, hints),
		// Nothing declared where the binary lives, so the Files entry is
		// this source's best guess and a miss is searched for rather than
		// failed. See InstallSpec.SearchFiles.
		SearchFiles: true,
	}
	if choice.ChecksumAsset != "" {
		spec.ChecksumURL = releaseDownloadURL(rr, version, choice.ChecksumAsset)
		spec.ChecksumAlg = algSHA256
		// NOT ChecksumDeclared: that flag means "upstream promises a
		// checksum" and its contract is to refuse the install if one
		// cannot be obtained. Here nobody promised anything — the digest
		// was DISCOVERED from the asset list — so setting it would turn
		// every upstream that drops its checksums file into a hard
		// failure for a tool that worked yesterday.
	}
	return spec, nil
}

// releaseDownloadURL is asset's download URL in the release tagged version
// of the repository at rr, the version and the asset escaped.
func releaseDownloadURL(rr releaseRef, version, asset string) string {
	tag, file := url.PathEscape(version), url.PathEscape(asset)
	if rr.Host == releaseHostGitLab {
		// GitLab serves release assets from the project's uploads path.
		return "https://gitlab.com/" + rr.Path + "/-/releases/" + tag + "/downloads/" + file
	}
	return "https://github.com/" + rr.Path + "/releases/download/" + tag + "/" + file
}

// releaseFiles decides which files to link into bin.
//
// A release ships no manifest of its contents, so the default is the
// tool's own name (right for 112 of 158 entries): a bare binary is
// renamed to it, an archive searched for it. ReleaseHints override both
// where a repository is known to differ.
func releaseFiles(name string, hints *ReleaseHints) []AquaFile {
	if hints == nil {
		return []AquaFile{{Name: name}}
	}
	// What lands in bin/ is upstream's binary set when the registry states
	// one — the shell calls what the binary is actually named: `qdns` is
	// a registry label for a binary named `q`.
	publish := hints.Bins
	if len(publish) == 0 {
		publish = []string{name}
	}
	out := make([]AquaFile, 0, len(publish))
	for _, b := range publish {
		f := AquaFile{Name: b}
		// Src is where to find it inside the artifact (Bin the file,
		// BinPath the directory), and both describe the TOOL's own
		// executable, never a sibling binary that travels with it.
		inner := b
		if b == name && hints.Bin != "" {
			inner = hints.Bin
		}
		if hints.BinPath != "" {
			f.Src = path.Join(hints.BinPath, inner)
		} else if inner != b {
			f.Src = inner
		}
		out = append(out, f)
	}
	return out
}

// listReleaseAssets returns the asset file names of one release, a GitLab
// release's links or every asset of a GitHub one, and the source at the home
// the release was read at, which its files download from. On either forge, a
// name that is not one file name, such as a link named "bin/tool", is no asset.
func (in *installer) listReleaseAssets(ctx context.Context, rr releaseRef, version string) ([]string, releaseRef, error) {
	rel, home, err := in.readRelease(ctx, rr, version)
	return assetNames(&rel), home, err
}

// readRelease is one release, and the source at the home it was read at.
func (in *installer) readRelease(ctx context.Context, rr releaseRef, version string) (forgeapi.Release, releaseRef, error) {
	rel, home, err := in.forges.of(rr.Host).releaseByTag(ctx, rr.Path, version)
	if err != nil {
		return forgeapi.Release{}, releaseRef{}, fmt.Errorf("list assets for %s %s: %w", rr.Path, version, err)
	}
	return rel, releaseRef{Host: rr.Host, Path: home}, nil
}

func assetNames(rel *forgeapi.Release) []string {
	names := make([]string, 0, len(rel.Assets))
	for i := range rel.Assets {
		if name := rel.Assets[i].Name; name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`) {
			names = append(names, name)
		}
	}
	return names
}
