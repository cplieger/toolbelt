package toolbelt

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/toolbelt/v3/internal/verdict"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
	goversion "github.com/hashicorp/go-version"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

// versionLookupBudget bounds one upstream request of a latest-version
// resolution, retries included (httpclient retries transient failures and honors
// 429 Retry-After inside this window).
const versionLookupBudget = 45 * time.Second

// latestResolutionBudget bounds one whole resolution, so a walk of many
// requests (tag pages, Go module prefixes, go.mod reads) cannot restart
// versionLookupBudget per request. A var so a test can shorten it.
var latestResolutionBudget = 2 * time.Minute

// maxGoModulePrefixes caps the elements of one go: package path, and so the
// prefixes walked, each costing a proxy request when it is a module path. The
// go command sets no limit; the deepest common command path, golang.org/x/tools's
// fieldalignment, has 9.
const maxGoModulePrefixes = 16

// maxGoPackagePathLen refuses a go: package path that cannot be built: go
// install extracts it under GOMODCACHE, and Linux refuses a path of PATH_MAX
// (4096) bytes or more with ENAMETOOLONG. Go itself sets no length limit.
const maxGoPackagePathLen = 4096

// versionResponseCap bounds one version-lookup response body.
const versionResponseCap = 4 << 20

// releaseListCap bounds the one read that streams every release of a package.
// npm's document for renovate was 75 MiB in December 2026.
const releaseListCap = 256 << 20

// errNoRelease is a source that has no release to give: an update leaves the
// tool where it is.
var errNoRelease = errors.New("no release to pick")

// errOnlyPrereleases is the answer of a lookup that finds nothing but
// prereleases, a Go module's retracted versions left out, for a tool that does
// not take them.
var errOnlyPrereleases = fmt.Errorf("%w, only prereleases; set prereleases on the tool to take them", errNoRelease)

// errAllRetracted is the answer of a Go module whose every listed version is
// retracted. The lookup does not ask @latest then: toolbelt's rule, where the
// go command may still try it.
var errAllRetracted = errors.New("every published version is retracted")

var errModuleRenamed = errors.New("the module at this path declares another module path")

var errModuleDirectives = errors.New("the go.mod of the picked version has a replace or exclude directive, which go install refuses")

// versionResolver finds the latest upstream version for a tool source.
// Results are cached in memory so Inventory can surface "update
// available" without network calls; the cache is refreshed by update
// and reconcile jobs.
type versionResolver struct {
	client *http.Client
	forges forges
	log    *slog.Logger
	cache  map[latestKey]decision
	// aptIdx ensures a package index exists before apt-cache runs: with
	// /var/lib/apt/lists empty, apt-cache answers "no Candidate line" and a
	// first apt add reads as a broken package name.
	aptIdx *aptIndex

	mu sync.Mutex
}

func newVersionResolver(client *http.Client, f forges, aptIdx *aptIndex, log *slog.Logger) *versionResolver {
	return &versionResolver{client: client, forges: f, log: log, cache: map[latestKey]decision{}, aptIdx: aptIdx}
}

// latestKey keys the latest-version cache: the answer for a source depends
// on whether the tool takes prereleases, by its own word or as its version is,
// and on the aqua fields
// latestAqua picks by, which a catalog refresh can change.
type latestKey struct {
	source        string
	repo          string
	aquaType      string
	versionSource string
	versionFilter string
	versionPrefix string
	allowPre      bool
	asVersion     bool
	first         bool
}

func toolLatestKey(t *Tool, aq *AquaPackage) latestKey {
	key := latestKey{source: t.Source, allowPre: t.Prereleases != nil && *t.Prereleases, asVersion: onPrerelease(t, aq), first: firstVersion(t)}
	if ref, ok := strings.CutPrefix(t.Source, SourceAqua+":"); ok {
		owner, repo, _ := aquaRepo(ref, aq)
		key.repo = owner + "/" + repo
	}
	if aq != nil {
		key.aquaType, key.versionSource = aq.Type, aq.VersionSource
		key.versionFilter, key.versionPrefix = aq.VersionFilter, aq.VersionPrefix
	}
	return key
}

// Cached is the last answer for the tool, empty when it was not asked for.
func (v *versionResolver) Cached(t *Tool, aq *AquaPackage) decision {
	key := toolLatestKey(t, aq)
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.cache[key]
}

// Latest resolves the newest upstream version for the tool. aq carries the catalog's aqua definition when the source is
// aqua: (for version_source/filter/prefix semantics). It is what the maker calls
// the newest, or the highest release of a source that names none; for a tool that
// takes prereleases, the highest version there is.
func (v *versionResolver) Latest(ctx context.Context, t *Tool, aq *AquaPackage) (string, error) {
	d, err := v.latest(ctx, t, aq)
	return d.take, err
}

// onPrerelease reports a tool that has no word on prereleases and whose version
// reads as one.
func onPrerelease(t *Tool, aq *AquaPackage) bool {
	kind := sourceKind(t.Source)
	return t.Prereleases == nil && kind != SourceApt && kind != SourceManual && orderOf(t.Source, aq).prerelease(t.Version)
}

// firstVersion reports a tool that has no version yet and no word on prereleases.
func firstVersion(t *Tool) bool { return t.Prereleases == nil && t.Version == "" }

// latest is Latest, and says whether prereleases counted and which release was passed
// over. Without a word on prereleases they count for a tool that is above what its
// maker calls the newest, and where there is nothing else. That version is asked for
// first, since makers also write finished ones as 4.7.2-stable.
func (v *versionResolver) latest(ctx context.Context, t *Tool, aq *AquaPackage) (decision, error) {
	// apt's index refresh runs under aptUpdateBudget, which is longer than
	// this budget.
	if !strings.HasPrefix(t.Source, SourceApt+":") {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, latestResolutionBudget)
		defer cancel()
	}
	pre := t.Prereleases != nil && *t.Prereleases
	latest, passed, err := v.resolve(ctx, t, pre, aq)
	alone := verdict.Is(err, errOnlyPrereleases)
	by := orderOf(t.Source, aq)
	switch {
	case !onPrerelease(t, aq) && !firstVersion(t), err != nil && !alone:
	case latest == "" || by.higher(t.Version, cmp.Or(passed.version, latest)):
		pre = true
		latest, passed, err = v.resolve(ctx, t, pre, aq)
	case alone:
		pre, err = true, nil
	}
	if err != nil {
		return decision{pre: pre}, err
	}
	if !validVersion(t.Source, latest) {
		return decision{pre: pre}, fmt.Errorf("upstream %s: %w", t.Source, versionRejected(t.Source))
	}
	d := decision{take: latest, pre: pre}
	d.passOver(passed, t.Version, by)
	return d, nil
}

// passedOver is a newest release without the file that aq's definition downloads, in
// whose place an older one is taken.
type passedOver struct{ version, file string }

// passOver notes passed, unless d takes a prerelease after it, and lets nobody go back
// for it but a row that stands at passed itself.
func (d *decision) passOver(passed passedOver, row string, by ordering) {
	if passed.version == "" || by.higher(d.take, passed.version) {
		return
	}
	d.passed = passedOver{version: textsafe.SanitizeSingleLine(passed.version), file: textsafe.SanitizeSingleLine(passed.file)}
	if row != "" && row != passed.version && !by.higher(d.take, row) {
		d.take = row
	}
}

// resolve is the newest version of t's source, and what was passed over for it.
func (v *versionResolver) resolve(ctx context.Context, t *Tool, allowPre bool, aq *AquaPackage) (latest string, passed passedOver, err error) {
	kind, ref, _ := strings.Cut(t.Source, ":")
	switch kind {
	case SourceAqua:
		return v.latestAqua(ctx, ref, aq, allowPre)
	case SourceNpm:
		latest, err = v.latestNpm(ctx, ref, allowPre)
	case SourcePip:
		latest, err = v.latestPyPI(ctx, ref, allowPre)
	case SourceCargo:
		latest, err = v.latestCrate(ctx, ref, allowPre)
	case SourceGo:
		latest, err = v.latestGoModule(ctx, ref, allowPre)
	case SourceRelease:
		latest, err = v.latestRelease(ctx, ref, allowPre)
	case SourceApt:
		latest, err = v.latestApt(ctx, ref)
	default:
		err = errors.New("no version source for this source kind")
	}
	return latest, passedOver{}, err
}

// latestRelease resolves the newest release tag of a forge repository.
//
// A release-backed tool's version IS the tag, so this reuses the same
// GitHub read the aqua source already uses. The registry's version_prefix
// hint is not applied here: the tag is what the download URL needs, and
// stripping a prefix would produce a version that names no release.
func (v *versionResolver) latestRelease(ctx context.Context, ref string, allowPre bool) (string, error) {
	rr, err := parseReleaseRef(ref)
	if err != nil {
		return "", err
	}
	switch rr.Host {
	case releaseHostGitLab:
		return v.latestGitLabRelease(ctx, rr, allowPre)
	default:
		rel, err := v.latestGitHubRelease(ctx, rr.Path)
		if !allowPre {
			return rel.TagName, err
		}
		return v.orPrerelease(ctx, rr.Path, rel.TagName, nil, err)
	}
}

// latestGitHubRelease is the release GitHub marks as the latest.
func (v *versionResolver) latestGitHubRelease(ctx context.Context, repo string) (forgeapi.Release, error) {
	rel, err := v.forges.github.latestRelease(ctx, repo)
	if failed, ok := err.(*forgeReadError); ok && failed.missing && v.hasPrerelease(ctx, repo) {
		return forgeapi.Release{}, fmt.Errorf("%s: %w", repo, errOnlyPrereleases)
	}
	if err != nil {
		return forgeapi.Release{}, err
	}
	if rel.TagName == "" {
		return forgeapi.Release{}, fmt.Errorf("%s has no latest release", repo)
	}
	return rel, nil
}

// hasPrerelease tells a repository that has published prereleases alone from
// one that is not there, since GitHub answers 404 for the latest release of both.
func (v *versionResolver) hasPrerelease(ctx context.Context, repo string) bool {
	found := false
	err := v.forges.github.newestReleases(ctx, repo, prereleasePages, func(rels []forgeapi.Release) bool {
		found = slices.ContainsFunc(rels, func(r forgeapi.Release) bool { return r.Prerelease && !r.Draft })
		return found
	})
	return err == nil && found
}

// orPrerelease is prereleaseAbove over a lookup of the release that ended with
// err: a repository without one is asked for its prereleases all the same.
func (v *versionResolver) orPrerelease(ctx context.Context, repo, release string, aq *AquaPackage, err error) (string, error) {
	if err != nil && !verdict.Is(err, errOnlyPrereleases) {
		return "", err
	}
	return v.prereleaseAbove(ctx, repo, release, aq)
}

// prereleaseAbove is the newest GitHub prerelease above release, or release
// when there is none; release is "" for a repository that has published
// prereleases alone. It looks no further back than the newest page that has
// one, and takes the highest x.y.z there and, among equal ones, the one
// published last, since makers name builds by a commit.
func (v *versionResolver) prereleaseAbove(ctx context.Context, repo, release string, aq *AquaPackage) (string, error) {
	prefix := ""
	if aq != nil {
		prefix = aq.VersionPrefix
	}
	best, bestV, bestAt := release, parseTagVersion(release, prefix), time.Time{}
	err := v.forges.github.newestReleases(ctx, repo, prereleasePages, func(rels []forgeapi.Release) bool {
		for i := range rels {
			r := &rels[i]
			ver := parseTagVersion(r.TagName, prefix)
			if ver == nil || !takesPrerelease(r, release, aq) {
				continue
			}
			later := best != release && ver.Core().Equal(bestV.Core()) && r.PublishedAt.After(bestAt)
			if bestV == nil || ver.Core().GreaterThan(bestV.Core()) || later {
				best, bestV, bestAt = r.TagName, ver, r.PublishedAt
			}
		}
		return best != release
	})
	if err != nil {
		return "", err
	}
	if best == "" {
		return "", fmt.Errorf("%s: %w", repo, errNoNumbered)
	}
	return best, nil
}

// takesPrerelease reports whether r is a prerelease, by GitHub's mark or its
// tag, that prereleaseAbove may pick beside release, "" for none. Left out are
// a tag of another product of the repository, one that is no x.y, such as a
// rolling nightly, and one that lacks the file aq installs.
func takesPrerelease(r *forgeapi.Release, release string, aq *AquaPackage) bool {
	prefix, filter := "", ""
	if aq != nil {
		prefix, filter = aq.VersionPrefix, aq.VersionFilter
	}
	return !r.Draft && (r.Prerelease || isPrereleaseTag(r.TagName, prefix)) && numberedTag.MatchString(r.TagName) &&
		(release == "" || tagWords(r.TagName) == tagWords(release)) &&
		prereleasePasses(r.TagName, prefix, filter) && carriesAsset(r, aq)
}

// errNoNumbered is a repository whose prereleases carry no version number.
var errNoNumbered = fmt.Errorf("%w, only prereleases without a version number the engine can install", errNoRelease)

// numberedTag matches a tag up to the end of its x.y. A tag without one, such as
// nightly-6435f85, has a hash or a date and no version.
var numberedTag = regexp.MustCompile(`^.*?\d+(?:\.\d+)+`)

// tagWords is a tag's text before its number, less a v: "v" and "envtest-v"
// name two products of one repository, "v" and "" the same one.
func tagWords(tag string) string {
	return strings.TrimSuffix(tag[:max(strings.IndexFunc(tag, func(r rune) bool { return r >= '0' && r <= '9' }), 0)], "v")
}

// prereleasePasses is tagPasses for a prerelease. Many definitions leave out
// "rc" and "beta" in their filter to follow releases alone, so the tag without
// its prerelease part counts as well.
func prereleasePasses(tag, prefix, filter string) bool {
	return tagPasses(tag, prefix, filter) || tagPasses(releaseTag(tag), prefix, filter)
}

// releaseTag is the release a prerelease tag leads to: go1.28 for go1.28rc1, and
// v1.31.0+k3s1 for v1.31.0-rc1+k3s1.
func releaseTag(tag string) string {
	number := numberedTag.FindString(tag)
	if number == "" {
		return tag
	}
	if at := strings.Index(tag, "+"); at >= 0 {
		return number + tag[at:]
	}
	return number
}

// carriesAsset reports whether r has the file aq's definition builds for it.
// Without a definition any file will do: the install picks among them.
func carriesAsset(r *forgeapi.Release, aq *AquaPackage) bool {
	if aq == nil {
		return len(r.Assets) > 0
	}
	_, ok := assetOf(r, aq)
	return ok
}

// assetOf is the file of r that aq's definition downloads, "" for a definition that
// takes r's version from elsewhere, of which only aq's word on r counts. The address
// decides, since an override can name another place than the definition's type.
func assetOf(r *forgeapi.Release, aq *AquaPackage) (name string, ok bool) {
	spec, err := aq.ResolveSpec(r.TagName)
	if err != nil {
		return "", aq.Type != aquaTypeGitHubRelease && aq.forHere(r.TagName)
	}
	file, ok := githubFileAt(spec.URL)
	if !ok || file.tag != r.TagName || !strings.EqualFold(file.repo, aq.RepoOwner+"/"+aq.RepoName) {
		return "", aq.forHere(r.TagName)
	}
	return file.name, slices.ContainsFunc(r.Assets, func(a forgeapi.Asset) bool { return a.Name == file.name })
}

// lacksFile reports whether r came out without the file aq's definition builds for it.
func lacksFile(r *forgeapi.Release, aq *AquaPackage) bool {
	name, ok := assetOf(r, aq)
	return name != "" && !ok
}

// latestGitLabRelease picks by version across every release, because GitLab
// marks no release as a prerelease and orders by release date
// (https://docs.gitlab.com/api/releases/#list-releases), so a back-branch
// patch released last would otherwise read as latest. A list with no
// version-shaped tag keeps GitLab's newest.
func (v *versionResolver) latestGitLabRelease(ctx context.Context, rr releaseRef, allowPre bool) (string, error) {
	rels, err := v.forges.gitlab.releases(ctx, rr.Path)
	if err != nil {
		return "", fmt.Errorf("%s on gitlab: %w", rr.Path, err)
	}
	var tags []string
	for i := range rels {
		if parseTagVersion(rels[i].TagName, "") != nil {
			tags = append(tags, rels[i].TagName)
		}
	}
	if len(tags) > 0 {
		if pick := latestTag(tags, "", allowPre); pick != "" {
			return pick, nil
		}
		return "", fmt.Errorf("%s on gitlab: %w", rr.Path, errOnlyPrereleases)
	}
	if len(rels) == 0 || rels[0].TagName == "" {
		return "", fmt.Errorf("%s has no releases", rr.Path)
	}
	return rels[0].TagName, nil
}

// latestApt reports the version apt would install: the distro's current
// candidate. An apt package has no upstream version of its own to track,
// so this is both the resolved version and the update signal, and it can
// go DOWN when Debian reverts a package.
func (v *versionResolver) latestApt(ctx context.Context, pkg string) (string, error) {
	if err := aptUnavailable(); err != nil {
		return "", err
	}
	version, err := aptPolicyCandidate(ctx, v.aptIdx, pkg)
	switch {
	case err == nil:
		return version, nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "", weburl.Fixed("the list of Debian packages was not ready in time", ErrUpstream)
	case v.aptIdx.ensureLists(ctx) != nil: // apt-cache knows no package then
		return "", weburl.Fixed("the list of Debian packages could not be fetched", ErrUpstream)
	}
	return "", err
}

// latestAqua resolves a package's latest version: the runtime's own
// release index when it publishes one; the tag list (filtered by
// version_filter/version_prefix) for github_tag versioning; else the
// release GitHub marks as the latest. A repository without one is asked for its
// tags where the artifact needs no release (latestPublished).
func (v *versionResolver) latestAqua(ctx context.Context, ref string, aq *AquaPackage, allowPre bool) (string, passedOver, error) {
	if feed, ok := runtimeVersionFeeds[ref]; ok {
		if allowPre && ref == golangGo {
			feed += allGoVersions
		}
		latest, err := v.latestFromFeed(ctx, weburl.New(feed), aq, allowPre)
		return latest, passedOver{}, err
	}
	// The feeds read no repository field, so only the GitHub reads check one.
	owner, repo, err := aquaRepo(ref, aq)
	if err != nil {
		return "", passedOver{}, err
	}
	if aq != nil && aq.VersionSource == "github_tag" {
		latest, err := v.latestGitHubTag(ctx, owner, repo, aq, allowPre)
		return latest, passedOver{}, err
	}
	return v.latestPublished(ctx, owner, repo, aq, allowPre)
}

// latestPublished is latestAqua for a repository whose maker marks a release as the
// latest. That one comes first even where a tag is enough, since a tag can name
// anything.
func (v *versionResolver) latestPublished(ctx context.Context, owner, repo string, aq *AquaPackage, allowPre bool) (string, passedOver, error) {
	at := owner + "/" + repo
	var rel forgeapi.Release
	var passed passedOver
	var err error
	if tagIsEnough(aq) {
		rel, err = v.forges.github.latestRelease(ctx, at)
		if failed, ok := err.(*forgeReadError); ok && failed.missing {
			tag, terr := v.latestGitHubTag(ctx, owner, repo, aq, allowPre)
			return tag, passed, terr
		}
	} else {
		rel, err = v.latestGitHubRelease(ctx, at)
	}
	tag := rel.TagName
	switch {
	case allowPre && verdict.Is(err, errOnlyPrereleases):
	case err != nil:
		return "", passed, err
	case aq != nil && (aq.refuses(tag) || lacksFile(&rel, aq)):
		if tag, passed, err = v.inPlaceOf(ctx, owner, repo, &rel, aq, allowPre); err != nil {
			return "", passed, err
		}
	}
	switch {
	case allowPre:
		best, err := v.prereleaseBeside(ctx, owner, repo, tag, aq)
		return best, passed, err
	case tag == "":
		return "", passed, fmt.Errorf("%s: %w", at, errOnlyPrereleases)
	}
	return tag, passed, nil
}

// inPlaceOf is what counts as the latest release where aq has nothing for latest, or
// latest lacks aq's file: another release, a tag where latest is no version of aq's at
// all, or latest itself, whose install then says what is wrong. It is "" where only
// prereleases are left.
func (v *versionResolver) inPlaceOf(ctx context.Context, owner, repo string, latest *forgeapi.Release, aq *AquaPackage, allowPre bool) (string, passedOver, error) {
	other, passed, err := v.newestInstallable(ctx, owner+"/"+repo, latest, aq)
	switch {
	case err != nil:
		return "", passedOver{}, err
	case other != "":
		return other, passed, nil
	case tagPasses(latest.TagName, aq.VersionPrefix, aq.VersionFilter):
		return latest.TagName, passedOver{}, nil
	}
	tag, err := v.latestGitHubTag(ctx, owner, repo, aq, false)
	if verdict.Is(err, errOnlyPrereleases) || allowPre && verdict.Is(err, errNoTagPasses) {
		return "", passedOver{}, nil
	}
	return tag, passedOver{}, err
}

// prereleaseBeside is prereleaseAbove, and where a tag is enough also a tag alone, if
// its numbers are higher.
func (v *versionResolver) prereleaseBeside(ctx context.Context, owner, repo, release string, aq *AquaPackage) (string, error) {
	best, err := v.prereleaseAbove(ctx, owner+"/"+repo, release, aq)
	if !tagIsEnough(aq) || err != nil && !verdict.Is(err, errNoNumbered) {
		return best, err
	}
	tags, terr := v.taggedVersions(ctx, owner, repo, aq, true)
	if terr != nil && !errors.Is(terr, errListPastCap) && !verdict.Is(terr, errNoTagPasses) {
		return "", terr
	}
	of := parseTagVersion(best, aq.VersionPrefix)
	tags = slices.DeleteFunc(tags, func(tag string) bool {
		if best != "" && tagWords(tag) != tagWords(best) || !numberedTag.MatchString(tag) || !isPrereleaseTag(tag, aq.VersionPrefix) {
			return true
		}
		return of != nil && !parseTagVersion(tag, aq.VersionPrefix).Core().GreaterThan(of.Core()) || !aq.forHere(tag)
	})
	if len(tags) == 0 {
		return best, err
	}
	return maxVersionTag(tags, aq.VersionPrefix), nil
}

// tagIsEnough reports whether aq's artifact can be there for a tag that has no
// release: it lies on the maker's own site, or in the repository itself.
func tagIsEnough(aq *AquaPackage) bool {
	return aq != nil && (aq.Type == aquaTypeHTTP || aq.Type == aquaTypeGitHubContent || aq.Type == aquaTypeGitHubArchive)
}

// refuses reports whether p has nothing to install for version on this machine: the
// tag is another product's, or the maker published it for another system alone.
func (p *AquaPackage) refuses(version string) bool {
	return !tagPasses(version, p.VersionPrefix, p.VersionFilter) || !p.forHere(version)
}

func (p *AquaPackage) forHere(version string) bool {
	d, err := p.flatten(version)
	return err == nil && d.fenced(version, runtime.GOARCH) == nil
}

// newestInstallable is the highest of the newest releases that has something for this
// machine, in place of latest, which has not, and what it passed over for it. Where no
// release has aq's file, it is the highest one that should; "" for none.
func (v *versionResolver) newestInstallable(ctx context.Context, repo string, latest *forgeapi.Release, aq *AquaPackage) (string, passedOver, error) {
	if !slices.ContainsFunc(aq.variants(), func(d *flatDef) bool { return d.fenced(latest.TagName, runtime.GOARCH) == nil }) {
		return "", passedOver{}, nil // it is for this machine at no version
	}
	in := replacements{aq: aq, latest: latest.TagName, lacking: !aq.refuses(latest.TagName), missing: map[string]string{}}
	in.add(latest)
	err := v.forges.github.newestReleases(ctx, repo, prereleasePages, func(rels []forgeapi.Release) bool {
		for i := range rels {
			if in.counts(&rels[i]) {
				in.add(&rels[i])
			}
		}
		return false // a repair of an older line can stand before it
	})
	if err != nil {
		return "", passedOver{}, err
	}
	tag, passed := in.choose()
	return tag, passed, nil
}

// replacements are the releases that may stand in for latest.
type replacements struct {
	aq     *AquaPackage
	latest string
	// lacking is a latest that aq should find its file in, and does not.
	lacking bool
	// tags are aq's versions, whole those of them that have its file, missing the
	// file the others lack.
	tags, whole []string
	missing     map[string]string
}

// odd reports whether the maker writes finished versions as 4.7.2-stable.
func (in *replacements) odd() bool {
	return in.lacking && isPrereleaseTag(in.latest, in.aq.VersionPrefix)
}

// counts reports whether r is a finished release of the same product, and not above
// one that only lacks the file.
func (in *replacements) counts(r *forgeapi.Release) bool {
	prefix := in.aq.VersionPrefix
	if r.TagName == in.latest || r.Draft || r.Prerelease || !in.odd() && isPrereleaseTag(r.TagName, prefix) {
		return false
	}
	// Without a prefix or a filter, only the words before the number tell the products
	// of one repository apart.
	if prefix == "" && tagPasses(in.latest, "", in.aq.VersionFilter) && tagWords(r.TagName) != tagWords(in.latest) {
		return false
	}
	limit, ver := parseTagVersion(in.latest, prefix), parseTagVersion(r.TagName, prefix)
	return !in.lacking || limit == nil || ver == nil || !ver.GreaterThan(limit)
}

func (in *replacements) add(r *forgeapi.Release) {
	if in.aq.refuses(r.TagName) {
		return
	}
	in.tags = append(in.tags, r.TagName)
	if file, ok := assetOf(r, in.aq); ok {
		in.whole = append(in.whole, r.TagName)
	} else {
		in.missing[r.TagName] = file
	}
}

func (in *replacements) choose() (string, passedOver) {
	top, pick := latestTag(in.tags, in.aq.VersionPrefix, in.odd()), latestTag(in.whole, in.aq.VersionPrefix, in.odd())
	if in.lacking {
		top = in.latest
	}
	if pick == "" || pick == top {
		return top, passedOver{}
	}
	return pick, passedOver{version: top, file: in.missing[top]}
}

// errAquaRef is an aqua ref whose first two parts are not GitHub names.
var errAquaRef = errors.New("aqua ref must be owner/repo")

// aquaRepo is the repository latestAqua reads for the package ref: the
// definition's when both repo_owner and repo_name are set, otherwise the
// ref's.
func aquaRepo(ref string, aq *AquaPackage) (owner, repo string, err error) {
	if aq != nil && aq.RepoOwner != "" && aq.RepoName != "" {
		owner, repo, err = aq.RepoOwner, aq.RepoName, errAquaRepo
	} else {
		owner, repo = refRepo(ref)
		err = errAquaRef
	}
	if validRepoPart(owner) && validRepoPart(repo) {
		err = nil
	}
	return owner, repo, err
}

// refRepo is the repository an aqua ref names: its first two parts, since a
// longer ref names a package inside owner/repo, as aqua's names do.
func refRepo(ref string) (owner, repo string) {
	owner, rest, _ := strings.Cut(ref, "/")
	repo, _, _ = strings.Cut(rest, "/")
	return owner, repo
}

// runtimeVersionFeeds maps an aqua ref to the project's first-party release
// index, which costs no GitHub API quota (a tag walk of nodejs/node is ten
// requests). A feed failure is not retried as a tag walk, which would spend
// the quota the feed exists to avoid.
var runtimeVersionFeeds = map[string]string{
	"nodejs/node": "https://nodejs.org/dist/index.json",
	golangGo:      "https://go.dev/dl/?mode=json",
}

const golangGo = "golang/go"

// allGoVersions asks go.dev for more than the supported releases.
const allGoVersions = "&include=all"

func (v *versionResolver) latestFromFeed(ctx context.Context, feedURL weburl.URL, aq *AquaPackage, allowPre bool) (string, error) {
	candidates, err := v.feedVersions(ctx, feedURL, aq, allowPre)
	if err != nil {
		return "", err
	}
	if pick := latestTag(candidates, versionPrefix(aq), allowPre); pick != "" {
		return pick, nil
	}
	return "", fmt.Errorf("%s: %w", feedURL, errOnlyPrereleases)
}

// feedVersions is every version of a runtime's index that passes the package's
// version_filter and version_prefix.
func (v *versionResolver) feedVersions(ctx context.Context, feedURL weburl.URL, aq *AquaPackage, allowPre bool) ([]string, error) {
	var releases []struct {
		Version string `json:"version"`
	}
	if err := v.getJSON(ctx, labelVersionFeed, feedURL, &releases); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(releases))
	for _, r := range releases {
		if r.Version != "" {
			names = append(names, r.Version)
		}
	}
	if len(names) == 0 {
		return nil, weburl.Fixed(fmt.Sprintf("the release list of %s names no version", feedURL), ErrUpstream)
	}
	candidates := passing(names, aq, allowPre)
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no version in %s passes the version filter", feedURL)
	}
	return candidates, nil
}

// passing is the names that aq's version_filter and version_prefix let through.
func passing(names []string, aq *AquaPackage, allowPre bool) []string {
	filter := ""
	if aq != nil {
		filter = aq.VersionFilter
	}
	passes := tagPasses
	if allowPre {
		passes = prereleasePasses
	}
	return slices.DeleteFunc(names, func(name string) bool { return !passes(name, versionPrefix(aq), filter) })
}

func versionPrefix(aq *AquaPackage) string {
	if aq == nil {
		return ""
	}
	return aq.VersionPrefix
}

// listPageCap bounds a paginated version-list walk. golang/go's tag list
// needs ~6 pages before go1* tags appear; 20 covers pathological repos while
// keeping the worst-case API cost bounded.
const listPageCap = 20

// listPageSize is the largest page both GitHub and GitLab serve
// (https://docs.gitlab.com/api/rest/#pagination).
const listPageSize = 100

// latestGitHubTag returns the newest repo tag passing the package's
// version_filter and version_prefix. The GitHub tags endpoint has NO
// documented ordering (golang/go's first page is 2012-era weekly.*
// tags), so — like aqua's own version getter — this paginates,
// collects every filter-passing candidate, and picks the maximum with
// latestTag, never trusting response order.
func (v *versionResolver) latestGitHubTag(ctx context.Context, owner, repo string, aq *AquaPackage, allowPre bool) (string, error) {
	candidates, err := v.taggedVersions(ctx, owner, repo, aq, allowPre)
	if err != nil {
		return "", err
	}
	if pick := latestTag(candidates, versionPrefix(aq), allowPre); pick != "" {
		return pick, nil
	}
	return "", fmt.Errorf("tags of the package's repository: %w", errOnlyPrereleases)
}

var errNoTagPasses = errors.New("no tag of the package's repository passes the version filter")

// taggedVersions is every tag that passes the package's version_filter and
// version_prefix.
func (v *versionResolver) taggedVersions(ctx context.Context, owner, repo string, aq *AquaPackage, allowPre bool) ([]string, error) {
	tags, err := v.forges.github.tags(ctx, owner+"/"+repo)
	if err != nil {
		return nil, fmt.Errorf("tags of the package's repository: %w", err)
	}
	names := make([]string, 0, len(tags))
	for _, t := range tags {
		names = append(names, t.Name)
	}
	candidates := passing(names, aq, allowPre)
	if len(candidates) == 0 {
		return nil, errNoTagPasses
	}
	return candidates, nil
}

// tagPasses reports whether a tag satisfies the package's version prefix
// and version_filter.
func tagPasses(name, prefix, filter string) bool {
	if prefix != "" && !strings.HasPrefix(name, prefix) {
		return false
	}
	return evalVersionFilter(filter, name, prefix)
}

// latestTag picks the highest candidate as maxVersionTag does, leaving out
// prereleases unless allowPre is set. Tags that parse as no version count
// only when none does. Empty means no candidate is eligible.
func latestTag(candidates []string, prefix string, allowPre bool) string {
	var versioned []string
	parsed := false
	for _, c := range candidates {
		ver := parseTagVersion(c, prefix)
		if ver == nil {
			continue
		}
		parsed = true
		if allowPre || !isPrerelease(c, prefix, ver) {
			versioned = append(versioned, c)
		}
	}
	switch {
	case len(versioned) > 0:
		return maxVersionTag(versioned, prefix)
	case parsed || len(candidates) == 0:
		return ""
	default:
		return maxVersionTag(candidates, prefix)
	}
}

// isPrereleaseTag reports whether tag parses as a version with a prerelease
// part (v27.0.0-alpha.0, go1.28rc1, a Go pseudo-version).
func isPrereleaseTag(tag, prefix string) bool {
	ver := parseTagVersion(tag, prefix)
	return ver != nil && isPrerelease(tag, prefix, ver)
}

// gluedCounter finds the counter of a prerelease word at the end of it: the 10
// of 2.0.0rc10 and 2.0.0-beta10, not a digit inside a commit's hash.
var gluedCounter = regexp.MustCompile(`(\d[.-]?(?i:alpha|beta|preview|pre|dev|rc|a|b))(\d+)\b`)

// isoDateVersion matches a date tag, which go-version reads as a year with a
// prerelease part ("2025-01-06" is 2025 with prerelease "01-06").
var isoDateVersion = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// isPrerelease decides from the tag, not ver.Original(): parseTagVersion
// parses nightly-2025-01-06 from its first digit, and that suffix is a date.
func isPrerelease(tag, prefix string, ver *goversion.Version) bool {
	return ver.Prerelease() != "" && !isoDateVersion.MatchString(trimTagPrefix(tag, prefix))
}

func trimTagPrefix(tag, prefix string) string {
	return strings.TrimPrefix(strings.TrimPrefix(tag, prefix), "v")
}

// maxVersionTag picks the highest candidate by go-version comparison
// (aqua's comparator), falling back to lexicographic order for tags
// that don't parse as versions.
func maxVersionTag(candidates []string, prefix string) string {
	best := candidates[0]
	bestV := parseTagVersion(best, prefix)
	for _, c := range candidates[1:] {
		cv := parseTagVersion(c, prefix)
		switch {
		case cv != nil && bestV != nil:
			if cv.GreaterThan(bestV) {
				best, bestV = c, cv
			}
		case cv != nil && bestV == nil:
			best, bestV = c, cv
		case cv == nil && bestV == nil:
			if c > best {
				best = c
			}
		}
	}
	return best
}

// parseTagVersion reads a tag's version, nil for none. A counter glued to its
// word counts as a number, so that rc10 is above rc9.
func parseTagVersion(tag, prefix string) *goversion.Version {
	s := gluedCounter.ReplaceAllString(trimTagPrefix(tag, prefix), "$1.$2")
	if ver, err := goversion.NewVersion(s); err == nil {
		return ver
	}
	// "go1.24.0" or "jq-1.8.2" carry an undeclared prefix; parse from the
	// first digit, since a lexicographic fallback ranks go1.9 above go1.24.
	if i := strings.IndexFunc(s, func(r rune) bool { return r >= '0' && r <= '9' }); i > 0 {
		if ver, err := goversion.NewVersion(s[i:]); err == nil {
			return ver
		}
	}
	return nil
}

// latestNpm is the version the maker's latest tag names or, with allowPre, the
// highest that any of its tags does: a maker publishes a prerelease under a tag
// of its own (https://docs.npmjs.com/cli/v11/commands/npm-dist-tag).
func (v *versionResolver) latestNpm(ctx context.Context, pkg string, allowPre bool) (string, error) {
	if allowPre {
		tags, err := v.npmTags(ctx, pkg)
		if err != nil {
			return "", err
		}
		if pick := latestTag(tags, "", true); pick != "" {
			return pick, nil
		}
		return "", noVersion("npm package", pkg)
	}
	// The dist-tag endpoint, never the full packument (/{pkg}), which lists
	// every version and overflows the response cap (typescript's is >4 MiB).
	var doc struct {
		Version string `json:"version"`
	}
	if err := v.getJSON(ctx, labelRegistry, weburl.New("https://registry.npmjs.org/"+url.PathEscape(pkg)+"/latest"), &doc); err != nil {
		return "", err
	}
	if doc.Version == "" {
		return "", noVersion("npm package", pkg)
	}
	if isPrereleaseTag(doc.Version, "") {
		return v.taggedNpmRelease(ctx, pkg, doc.Version)
	}
	return doc.Version, nil
}

// taggedNpmRelease is the highest release a tag names, for a maker whose latest
// tag names a prerelease. Without one it is that prerelease beside
// errOnlyPrereleases: another tag may name a higher one, of every night say.
func (v *versionResolver) taggedNpmRelease(ctx context.Context, pkg, latest string) (string, error) {
	tags, err := v.npmTags(ctx, pkg)
	if err != nil {
		return "", err
	}
	if pick := latestTag(tags, "", false); pick != "" {
		return pick, nil
	}
	return latest, fmt.Errorf("npm package %q: %w", pkg, errOnlyPrereleases)
}

// npmTags is the version each of pkg's tags names, without systemBuild's.
func (v *versionResolver) npmTags(ctx context.Context, pkg string) ([]string, error) {
	var tags map[string]string
	err := v.getJSON(ctx, labelRegistry, weburl.New("https://registry.npmjs.org/-/package/"+url.PathEscape(pkg)+"/dist-tags"), &tags)
	return slices.DeleteFunc(slices.Collect(maps.Values(tags)), systemBuild.MatchString), err
}

// systemBuild matches a version for one system that a maker publishes beside the
// one for all, 1.0.0-rc.1-linux-x64, by the names of
// https://nodejs.org/api/process.html#processplatform.
var systemBuild = regexp.MustCompile(`-(aix|android|darwin|freebsd|linux|openbsd|sunos|win32)\b`)

// latestPyPI reads info.version from PyPI's JSON for pkg, the newest release.
// The document also holds every release's files, several MiB for a busy
// package, and info comes first, so the read stops after it, under
// versionResponseCap. With allowPre the releases are read too, under
// releaseListCap, for the highest one with a file its maker did not withdraw.
func (v *versionResolver) latestPyPI(ctx context.Context, pkg string, allowPre bool) (string, error) {
	limit := int64(versionResponseCap)
	if allowPre {
		limit = releaseListCap
	}
	doc, err := streamJSON(ctx, v, pypiURL(pkg), limit, func(r io.Reader) (pypiDocument, error) { return readPyPI(r, allowPre) })
	if err != nil {
		return "", err
	}
	version := doc.latest()
	switch {
	case version == "":
		return "", noVersion("pypi package", pkg)
	case !allowPre && isPrereleaseTag(pythonTag(version), ""):
		return "", fmt.Errorf("pypi package %q: %w", pkg, errOnlyPrereleases)
	}
	return version, nil
}

func pypiURL(pkg string) weburl.URL {
	return weburl.New("https://pypi.org/pypi/" + url.PathEscape(pkg) + "/json")
}

// streamJSON GETs u and reads at most limit bytes of its answer with read,
// which keeps what it needs, so a document of many MiB costs little memory. It
// retries as fetchJSON does.
func streamJSON[T any](ctx context.Context, v *versionResolver, u weburl.URL, limit int64, read func(io.Reader) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, versionLookupBudget)
	defer cancel()
	out, err := httpclient.Do(ctx, func(ctx context.Context) (T, error) {
		return streamOnce(ctx, v, u, limit, read)
	}, httpclient.WithMaxAttempts(3), httpclient.WithLabel(labelRegistry), httpclient.WithLogger(v.log),
		httpclient.WithRateLimitRetry(httpclient.RetryAfterCap))
	if err != nil {
		return out, requestError(hostRequest(u), err)
	}
	return out, nil
}

// streamOnce is one attempt, whose error streamJSON renders. A status keeps its
// Retry-After for httpclient.Do, and a failure a retry cannot change is
// Permanent, as GetBytes leaves a body read unretried.
func streamOnce[T any](ctx context.Context, v *versionResolver, u weburl.URL, limit int64, read func(io.Reader) (T, error)) (out T, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Raw(), http.NoBody)
	if err != nil {
		return out, httpclient.Permanent(err)
	}
	nameClient(req)
	res, err := v.client.Do(req)
	if err != nil {
		return out, err
	}
	defer res.Body.Close()
	if statusErr := httpclient.CheckStatus(res); statusErr != nil {
		return out, retryAfterError{err: statusErr, wait: httpclient.ParseRetryAfter(res.Header.Get("Retry-After"))}
	}
	body := &countingReader{r: io.LimitReader(res.Body, limit)}
	out, err = read(body)
	switch {
	case body.err != nil:
		return out, httpclient.Permanent(body.err)
	case err != nil && body.n >= limit:
		// What it looks for was not in the first bytes, which a retry does not
		// change.
		return out, weburl.Fixed(fmt.Sprintf("no info in the first %d bytes", limit), httpclient.NewResponseTooLargeError(limit))
	case err != nil:
		return out, httpclient.Permanent(weburl.Fixed("response is not the expected JSON", ErrUpstream))
	}
	return out, nil
}

// retryAfterError carries a status answer's Retry-After to httpclient.Do, as
// GetBytes honours it.
type retryAfterError struct {
	err  error
	wait time.Duration
}

func (h retryAfterError) Error() string                 { return h.err.Error() }
func (h retryAfterError) Unwrap() error                 { return h.err }
func (h retryAfterError) RetryAfterHint() time.Duration { return h.wait }

// countingReader counts the bytes read through it and keeps the first read
// failure, so a reset mid-body is not taken for a bad document.
type countingReader struct {
	r   io.Reader
	err error
	n   int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if err != nil && !errors.Is(err, io.EOF) && c.err == nil {
		c.err = err
	}
	return n, err
}

// pypiDocument is what the engine reads of PyPI's document for a package:
// the newest release and, when asked for, every release.
type pypiDocument struct {
	version  string
	releases []offer
}

// latest is the version the document names or a higher one of its releases.
func (d *pypiDocument) latest() string {
	if parseTagVersion(pythonTag(d.version), "") == nil {
		// One go-version cannot rank, such as 1!1.0.
		return d.version
	}
	names := []string{d.version}
	for _, o := range d.releases {
		if !o.withdrawn {
			names = append(names, o.version)
		}
	}
	return highestPythonRelease(names)
}

// errInfoRead stops readPyPI's walk once the info member is decoded.
var errInfoRead = errors.New("info read")

// readPyPI walks PyPI's document to its "info" member and reads no further, or
// with all to its "releases" too.
func readPyPI(r io.Reader, all bool) (pypiDocument, error) {
	dec := jsontext.NewDecoder(r)
	var doc pypiDocument
	err := eachMember(dec, func(key string) error {
		switch {
		case key == "releases" && all:
			var err error
			doc.releases, err = pypiReleases(dec)
			return err
		case key != "info":
			return dec.SkipValue()
		}
		var info struct {
			Version string `json:"version"`
		}
		if err := jsonv2.UnmarshalDecode(dec, &info); err != nil {
			return err
		}
		doc.version = info.Version
		if all {
			return nil
		}
		return errInfoRead
	})
	if err != nil && !errors.Is(err, errInfoRead) {
		return pypiDocument{}, err
	}
	return doc, nil
}

// pypiReleases reads each release with the time of its last file. One without
// a file, or whose every file its maker withdrew ("yanked",
// https://peps.python.org/pep-0592/), is withdrawn.
func pypiReleases(dec *jsontext.Decoder) ([]offer, error) {
	var out []offer
	err := eachMember(dec, func(release string) error {
		var files []struct {
			Uploaded time.Time `json:"upload_time_iso_8601"`
			Yanked   bool      `json:"yanked"`
		}
		if err := jsonv2.UnmarshalDecode(dec, &files); err != nil {
			return err
		}
		o := offer{version: release, withdrawn: true}
		for _, f := range files {
			o.withdrawn = o.withdrawn && f.Yanked
			if f.Uploaded.After(o.out) {
				o.out = f.Uploaded
			}
		}
		out = append(out, o)
		return nil
	})
	return out, err
}

// highestPythonRelease is the highest of releases, "" for none.
func highestPythonRelease(releases []string) string {
	written := map[string]string{}
	var tags []string
	for _, r := range releases {
		if r != "" {
			tag := pythonTag(r)
			written[tag] = r
			tags = append(tags, tag)
		}
	}
	return written[latestTag(tags, "", true)]
}

// pythonTag writes a Python version so that parseTagVersion orders it as
// Python does, a ".dev" release below every other prerelease and a ".post" one
// above its release
// (https://packaging.python.org/en/latest/specifications/version-specifiers/).
func pythonTag(version string) string {
	return strings.Replace(strings.Replace(version, ".dev", "-0.dev.", 1), ".post", ".0.0.0.", 1)
}

func (v *versionResolver) latestCrate(ctx context.Context, name string, allowPre bool) (string, error) {
	var doc struct {
		Crate struct {
			Max       string `json:"max_version"`
			MaxStable string `json:"max_stable_version"`
			Newest    string `json:"newest_version"`
		} `json:"crate"`
	}
	if err := v.getJSON(ctx, labelRegistry, weburl.New("https://crates.io/api/v1/crates/"+url.PathEscape(name)), &doc); err != nil {
		return "", err
	}
	if allowPre && doc.Crate.Max != "" {
		return doc.Crate.Max, nil
	}
	if doc.Crate.MaxStable != "" {
		return doc.Crate.MaxStable, nil
	}
	if doc.Crate.Newest != "" {
		return "", fmt.Errorf("crate %q: %w", name, errOnlyPrereleases)
	}
	return "", noVersion("crate", name)
}

// noVersion is the failure of a registry that knows what was asked and names no
// version of it, which each of them promises: its fault, not the caller's.
func noVersion(kind, name string) error {
	return weburl.Fixed(fmt.Sprintf("the registry's answer for %s %q names no version", kind, name), ErrUpstream)
}

// latestGoModule resolves a go: package path to the latest version of the
// longest path prefix the Go module proxy knows as a module. It reads the
// proxy's metadata only, so unlike the go command it does not check that the
// module provides the package.
func (v *versionResolver) latestGoModule(ctx context.Context, pkgPath string, allowPre bool) (string, error) {
	return v.goModuleVersion(ctx, pkgPath, func(versions []string) string { return highestModuleVersion(versions, allowPre) })
}

// goModuleVersion is latestGoModule for the version that pick takes, "" for
// none.
func (v *versionResolver) goModuleVersion(ctx context.Context, pkgPath string, pick func(versions []string) string) (string, error) {
	if len(pkgPath) >= maxGoPackagePathLen {
		return "", fmt.Errorf("go package path of %d bytes reaches the %d-byte limit", len(pkgPath), maxGoPackagePathLen)
	}
	if n := strings.Count(pkgPath, "/") + 1; n > maxGoModulePrefixes {
		return "", fmt.Errorf("go package path has %d elements, more than the %d the engine looks up", n, maxGoModulePrefixes)
	}
	// CheckImportPath's error quotes the path and its bad element.
	if module.CheckImportPath(pkgPath) != nil {
		return "", errors.New("invalid go package path")
	}
	for _, mod := range goModulePrefixes(pkgPath) {
		ver, found, err := v.moduleVersion(ctx, mod, pick)
		if err != nil {
			return "", err
		}
		if found {
			return ver, nil
		}
	}
	return "", fmt.Errorf("no module on the Go module proxy provides package %q", pkgPath)
}

// goModulePrefixes lists pkgPath and its parents, longest first, so a nested
// module wins over its parent.
func goModulePrefixes(pkgPath string) []string {
	var out []string
	for p := pkgPath; p != "." && p != "/"; p = path.Dir(p) {
		out = append(out, p)
	}
	return out
}

// moduleVersion reads from the proxy the version of one module that pick takes;
// found is false when the proxy has no such module.
func (v *versionResolver) moduleVersion(ctx context.Context, modPath string, pick func([]string) string) (version string, found bool, err error) {
	// EscapePath refuses a prefix that is not a module path, which names none.
	esc, err := module.EscapePath(modPath)
	if err != nil {
		return "", false, nil
	}
	l := &moduleLookup{v: v, path: modPath, base: "https://proxy.golang.org/" + esc + "/@", mods: map[string][]byte{}}
	return l.version(ctx, pick)
}

// moduleLookup is one module's lookup on the proxy
// (https://go.dev/ref/mod#goproxy-protocol): the list read once, each go.mod
// at most once.
type moduleLookup struct {
	v    *versionResolver
	mods map[string][]byte // raw go.mod bytes by version
	path string            // the module path, already checked
	base string            // https://proxy.golang.org/<escaped path>/@
}

func (l *moduleLookup) version(ctx context.Context, pick func([]string) string) (version string, found bool, err error) {
	candidates, found, err := l.candidates(ctx)
	if err != nil || !found {
		return "", false, err
	}
	// Retractions only remove versions, so no go.mod can give the row a
	// version the candidates lack.
	if pick(candidates) == "" {
		return "", false, l.refusal(errOnlyPrereleases)
	}
	source, err := l.retractionSource(ctx, candidates)
	if err != nil {
		return "", false, err
	}
	retracted, err := l.retractions(ctx, source)
	if err != nil {
		return "", false, err
	}
	survivors := slices.DeleteFunc(slices.Clone(candidates), func(ver string) bool {
		return slices.ContainsFunc(retracted, func(r modfile.VersionInterval) bool {
			return semver.Compare(r.Low, ver) <= 0 && semver.Compare(ver, r.High) <= 0
		})
	})
	if len(survivors) == 0 {
		return "", false, l.refusal(errAllRetracted)
	}
	// The go command drops the retracted versions before the highest
	// compatible one decides +incompatible, so the survivors decide anew.
	eligible, err := l.withoutShadowedIncompatible(ctx, survivors)
	if err != nil {
		return "", false, err
	}
	picked := pick(eligible)
	if picked == "" {
		return "", false, l.refusal(errOnlyPrereleases)
	}
	if err := l.checkPick(ctx, picked); err != nil {
		return "", false, err
	}
	return picked, true, nil
}

// candidates lists the module's tags from its version list, or the version
// its @latest names when the list holds none. The list comes first because
// @latest can lag it.
func (l *moduleLookup) candidates(ctx context.Context) (versions []string, found bool, err error) {
	body, err := l.get(ctx, "v/list")
	if isNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	for line := range strings.Lines(string(body)) {
		// The go command reads a line's first field only
		// (cmd/go/internal/modfetch, proxyRepo.Versions).
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		ver := fields[0]
		if !semver.IsValid(ver) {
			return nil, false, l.proxyFailure("the module proxy's version list is not a list of versions")
		}
		// A pseudo-version is no tag, and the go command skips it too; one
		// comes only from @latest.
		if !module.IsPseudoVersion(ver) && isModuleVersion(l.path, ver) {
			versions = append(versions, ver)
		}
	}
	if len(versions) > 0 {
		return versions, true, nil
	}
	ver, found, err := l.latestQuery(ctx)
	if err != nil || !found {
		return nil, false, err
	}
	return []string{ver}, true, nil
}

// latestQuery reads @latest, which for a module with no tag names a
// pseudo-version of its newest commit, a prerelease.
func (l *moduleLookup) latestQuery(ctx context.Context) (version string, found bool, err error) {
	body, err := l.get(ctx, "latest")
	if isNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	// The proxy's RevInfo, of which the lookup reads Version and Time. Time
	// is decoded with time.Time's JSON rules, as the go command decodes it, so
	// a Time the go command refuses is the proxy's failure.
	var info struct {
		Time    time.Time `json:"Time"`
		Version string    `json:"Version"`
	}
	if json.Unmarshal(body, &info) != nil {
		return "", false, l.proxyFailure("the module proxy's @latest answer does not decode")
	}
	if !isModuleVersion(l.path, info.Version) {
		return "", false, l.proxyFailure("the module proxy's @latest answer is not a version of it")
	}
	return info.Version, true, nil
}

// retractionSource is the version whose go.mod carries the retractions the go
// command applies: its "latest" with retractions ignored, the highest release
// or else the highest prerelease, whatever the row is recorded at
// (https://go.dev/ref/mod#go-mod-file-retract).
func (l *moduleLookup) retractionSource(ctx context.Context, candidates []string) (string, error) {
	eligible, err := l.withoutShadowedIncompatible(ctx, candidates)
	if err != nil {
		return "", err
	}
	if rel := highestModuleVersion(eligible, false); rel != "" {
		return rel, nil
	}
	return highestModuleVersion(eligible, true), nil
}

// retractions reads the intervals source's go.mod retracts. The file is
// parsed laxly, as the go command reads it, but lax parsing drops a malformed
// interval silently and takes any string as a bound. So the retract
// statements are parsed again strictly on their own, and each bound must be a
// canonical version: a lookup that cannot read every retraction picks
// nothing, where the go command's lax read may skip the directive or apply
// the interval it can read and drop the tokens after it.
func (l *moduleLookup) retractions(ctx context.Context, source string) ([]modfile.VersionInterval, error) {
	body, err := l.goMod(ctx, source)
	if err != nil {
		return nil, err
	}
	lax, err := modfile.ParseLax("go.mod", body, nil)
	if err != nil {
		return nil, l.proxyFailure("a go.mod it reads for retractions does not parse")
	}
	const malformed = "a go.mod it reads for retractions has a retract directive it cannot read"
	strict, err := modfile.Parse("go.mod", retractText(body, lax.Syntax), nil)
	if err != nil {
		return nil, l.proxyFailure(malformed)
	}
	out := make([]modfile.VersionInterval, 0, len(strict.Retract))
	for _, r := range strict.Retract {
		if !isCanonicalVersion(r.Low) || !isCanonicalVersion(r.High) || semver.Compare(r.Low, r.High) > 0 {
			return nil, l.proxyFailure(malformed)
		}
		out = append(out, r.VersionInterval)
	}
	return out, nil
}

// retractText returns body's retract statements as written. It copies the
// bytes rather than printing f, because parsing rewrites a statement's
// tokens: a quoted "(" comes back bare.
func retractText(body []byte, f *modfile.FileSyntax) []byte {
	var out []byte
	for _, stmt := range f.Stmt {
		var tokens []string
		switch s := stmt.(type) {
		case *modfile.Line:
			tokens = s.Token
		case *modfile.LineBlock:
			tokens = s.Token
		default:
			continue
		}
		if len(tokens) == 0 || tokens[0] != "retract" {
			continue
		}
		start, end := stmt.Span()
		stop := len(body)
		if i := bytes.IndexByte(body[end.Byte:], '\n'); i >= 0 {
			stop = end.Byte + i
		}
		out = append(out, body[start.Byte:stop]...)
		out = append(out, '\n')
	}
	return out
}

func isCanonicalVersion(ver string) bool {
	return semver.IsValid(ver) && module.CanonicalVersion(ver) == ver
}

// withoutShadowedIncompatible drops the +incompatible versions when the
// highest compatible version has a go.mod of its own, as the go command's
// filterVersions does: the module then supports modules at that major, and a
// legacy v2+ tag is no upgrade. A compatible prerelease decides too. As in
// the go command, only the file's bytes decide, so it need not parse.
func (l *moduleLookup) withoutShadowedIncompatible(ctx context.Context, versions []string) ([]string, error) {
	compatible := slices.DeleteFunc(slices.Clone(versions), isIncompatible)
	if len(compatible) == 0 || len(compatible) == len(versions) {
		return versions, nil
	}
	mod, err := l.goMod(ctx, slices.MaxFunc(compatible, semver.Compare))
	if err != nil {
		return nil, err
	}
	if bytes.Equal(mod, legacyGoMod(l.path)) {
		return versions, nil
	}
	return compatible, nil
}

// legacyGoMod is the go.mod the proxy synthesizes for a version without one
// (cmd/go/internal/modfetch LegacyGoMod).
func legacyGoMod(modPath string) []byte {
	return []byte("module " + modfile.AutoQuote(modPath) + "\n")
}

func isIncompatible(ver string) bool {
	return strings.HasSuffix(ver, "+incompatible")
}

// checkPick holds the picked version's go.mod to what go install
// path@version needs of it: a strict parse and no replace or exclude directive
// (cmd/go/internal/load, PackagesAndErrorsOutsideModule), and this module's
// path (cmd/go/internal/modload, goModSummary).
func (l *moduleLookup) checkPick(ctx context.Context, version string) error {
	body, err := l.goMod(ctx, version)
	if err != nil {
		return err
	}
	f, err := modfile.Parse("go.mod", body, nil)
	switch {
	case err != nil:
		return l.proxyFailure("the go.mod of the picked version does not parse")
	case f.Module == nil || f.Module.Mod.Path == "":
		return l.proxyFailure("the go.mod of the picked version names no module")
	case module.CheckPath(f.Module.Mod.Path) != nil:
		return l.proxyFailure("the go.mod of the picked version declares an invalid module path")
	case f.Module.Mod.Path != l.path:
		return l.refusal(errModuleRenamed)
	case len(f.Replace) > 0 || len(f.Exclude) > 0:
		return l.refusal(errModuleDirectives)
	default:
		return nil
	}
}

// goMod reads the module's go.mod at version, one the proxy named in its
// list or its @latest. The proxy serves a go.mod for every version it names,
// so a missing one is the proxy's failure.
func (l *moduleLookup) goMod(ctx context.Context, version string) ([]byte, error) {
	if body, ok := l.mods[version]; ok {
		return body, nil
	}
	escVer, err := module.EscapeVersion(version)
	if err != nil {
		return nil, l.proxyFailure("a version it names does not escape")
	}
	body, err := l.get(ctx, "v/"+escVer+".mod")
	if isNotFound(err) {
		return nil, weburl.Fixed(fmt.Sprintf("go module %q: the module proxy serves no go.mod for a version it names", l.path), upstreamError{ErrUpstream, err})
	}
	if err != nil {
		return nil, err
	}
	l.mods[version] = body
	return body, nil
}

// get reads base+suffix. The proxy answers 200 for every read it serves, as
// the go command requires, but GetBytes takes any 2xx. So the status of the
// attempt GetBytes returned decides, ahead of a body failure: another 2xx,
// such as a 204 that would read as an empty list or a 206 past the size cap,
// is the proxy's failure.
func (l *moduleLookup) get(ctx context.Context, suffix string) ([]byte, error) {
	u := weburl.New(l.base + suffix)
	ctx, cancel := context.WithTimeout(ctx, versionLookupBudget)
	defer cancel()
	var status int
	body, err := httpclient.GetBytes(ctx, l.v.client, u.Raw(),
		httpclient.WithMaxAttempts(3),
		httpclient.WithMaxBodyBytes(versionResponseCap),
		httpclient.WithLabel(labelRegistry),
		httpclient.WithLogger(l.v.log),
		httpclient.WithObserver(httpclient.Observer{Attempt: func(a httpclient.Attempt) { status = a.Status }}),
	)
	if status != http.StatusOK && (err == nil || status/100 == 2) {
		return nil, weburl.Fixed(fmt.Sprintf("%s: HTTP %d", hostRequest(u), status), ErrUpstream)
	}
	if err != nil {
		return nil, requestError(hostRequest(u), err)
	}
	return body, nil
}

// proxyFailure marks text as the proxy's failure; text must quote nothing
// the proxy sent.
func (l *moduleLookup) proxyFailure(text string) error {
	return weburl.Fixed(fmt.Sprintf("go module %q: %s", l.path, text), ErrUpstream)
}

func (l *moduleLookup) refusal(err error) error {
	return fmt.Errorf("go module %q: %w", l.path, err)
}

// highestModuleVersion picks the highest version, leaving out prereleases
// unless allowPre is set. Empty means none is eligible.
func highestModuleVersion(candidates []string, allowPre bool) string {
	if !allowPre {
		candidates = slices.DeleteFunc(slices.Clone(candidates), func(ver string) bool {
			return semver.Prerelease(ver) != ""
		})
	}
	if len(candidates) == 0 {
		return ""
	}
	return slices.MaxFunc(candidates, semver.Compare)
}

// isModuleVersion reports whether ver is a version modPath can carry:
// canonical semver at the path's major, with +incompatible only above v1 on a
// path with no major suffix (https://go.dev/ref/mod#incompatible-versions).
// module.Check alone admits +incompatible where that rule refuses it.
func isModuleVersion(modPath, ver string) bool {
	if !isCanonicalVersion(ver) {
		return false
	}
	base, incompatible := strings.CutSuffix(ver, "+incompatible")
	_, pathMajor, _ := module.SplitPathVersion(modPath)
	if incompatible {
		return pathMajor == "" && !module.MatchPathMajor(base, "")
	}
	return module.MatchPathMajor(base, pathMajor)
}

// isNotFound reports whether err is the proxy saying it has no such module
// or version: 404 or 410, per https://go.dev/ref/mod#goproxy-protocol.
func isNotFound(err error) bool {
	se, ok := errors.AsType[*httpclient.StatusError](err)
	return ok && (se.Code == http.StatusNotFound || se.Code == http.StatusGone)
}

// clientName is the engine's User-Agent at a registry. crates.io refuses Go's
// own (https://crates.io/data-access).
const clientName = "tool-installer/1.0"

func nameClient(r *http.Request) { r.Header.Set("User-Agent", clientName) }

// Labels name a lookup in httpclient's log lines (its operation attribute).
const (
	labelRegistry    = "registry lookup"
	labelVersionFeed = "version feed"
)

func (v *versionResolver) getJSON(ctx context.Context, label string, u weburl.URL, out any) error {
	ctx, cancel := context.WithTimeout(ctx, versionLookupBudget)
	defer cancel()
	return fetchJSON(ctx, v.client, v.log, label, u, versionResponseCap, out)
}

// fetchJSON GETs u into out, logging retries to log under label. Its errors
// name the host, never the URL or the body, and keep no decoder error, which
// can quote the response.
func fetchJSON(ctx context.Context, client *http.Client, log *slog.Logger, label string, u weburl.URL, maxBytes int64, out any) error {
	op := hostRequest(u)
	body, err := httpclient.GetBytes(ctx, client, u.Raw(),
		httpclient.WithMaxAttempts(3),
		httpclient.WithMaxBodyBytes(maxBytes),
		httpclient.WithLabel(label),
		httpclient.WithLogger(log),
		httpclient.WithHeaders(nameClient),
	)
	if err != nil {
		return requestError(op, err)
	}
	if json.Unmarshal(body, out) != nil {
		return weburl.Fixed(op+": response is not the expected JSON", ErrUpstream)
	}
	return nil
}

// hostRequest names a request by its URL's host, the only part of a URL an
// error may show.
func hostRequest(u weburl.URL) string {
	if h := u.Hostname(); h != "" {
		return h + " request"
	}
	return "request"
}
