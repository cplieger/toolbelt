package toolbelt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/jsonx/v2"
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

// errOnlyPrereleases is the answer of a lookup that finds nothing but
// prereleases, a Go module's retracted versions left out, for a tool not
// recorded at one.
var errOnlyPrereleases = errors.New("no release to pick, only prereleases; record a prerelease version to follow them")

// errIncompleteWalk is the answer of a paginated list still full at
// listPageCap: a later page may hold the highest version.
var errIncompleteWalk = errors.New("the version list runs past the page cap")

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
	log    *slog.Logger
	cache  map[latestKey]string
	// aptIdx ensures a package index exists before apt-cache runs: with
	// /var/lib/apt/lists empty, apt-cache answers "no Candidate line" and a
	// first apt add reads as a broken package name.
	aptIdx *aptIndex

	mu sync.Mutex
}

func newVersionResolver(client *http.Client, aptIdx *aptIndex, log *slog.Logger) *versionResolver {
	return &versionResolver{client: client, log: log, cache: map[latestKey]string{}, aptIdx: aptIdx}
}

// latestKey keys the latest-version cache: the answer for a source depends
// on whether the recorded version admits prereleases and on the aqua fields
// latestAqua picks by, which a catalog refresh can change.
type latestKey struct {
	source        string
	repo          string
	aquaType      string
	versionSource string
	versionFilter string
	versionPrefix string
	allowPre      bool
}

func toolLatestKey(t *Tool, aq *AquaPackage) latestKey {
	key := latestKey{source: t.Source, allowPre: recordedPrerelease(t, aq)}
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

// Cached returns the cached latest version for the tool, if any.
func (v *versionResolver) Cached(t *Tool, aq *AquaPackage) string {
	key := toolLatestKey(t, aq)
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.cache[key]
}

// Latest resolves the newest upstream version for the tool and caches
// it. aq carries the catalog's aqua definition when the source is
// aqua: (for version_source/filter/prefix semantics). Where the engine
// picks the highest of a version list, a prerelease counts only when the
// tool's recorded version is itself a prerelease.
func (v *versionResolver) Latest(ctx context.Context, t *Tool, aq *AquaPackage) (string, error) {
	key := toolLatestKey(t, aq)
	// apt's index refresh runs under aptUpdateBudget, which is longer than
	// this budget.
	if !strings.HasPrefix(t.Source, SourceApt+":") {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, latestResolutionBudget)
		defer cancel()
	}
	latest, err := v.resolve(ctx, t.Source, key.allowPre, aq)
	if err != nil {
		return "", err
	}
	if !validVersion(t.Source, latest) {
		return "", fmt.Errorf("upstream %s: %w", t.Source, versionRejected(t.Source))
	}
	v.mu.Lock()
	v.cache[key] = latest
	v.mu.Unlock()
	return latest, nil
}

func recordedPrerelease(t *Tool, aq *AquaPackage) bool {
	prefix := ""
	if aq != nil {
		prefix = aq.VersionPrefix
	}
	return isPrereleaseTag(t.Version, prefix)
}

func (v *versionResolver) resolve(ctx context.Context, source string, allowPre bool, aq *AquaPackage) (string, error) {
	kind, ref, _ := strings.Cut(source, ":")
	switch kind {
	case SourceAqua:
		return v.latestAqua(ctx, ref, aq, allowPre)
	case SourceNpm:
		return v.latestNpm(ctx, ref)
	case SourcePip:
		return v.latestPyPI(ctx, ref)
	case SourceCargo:
		return v.latestCrate(ctx, ref)
	case SourceGo:
		return v.latestGoModule(ctx, ref, allowPre)
	case SourceRelease:
		return v.latestRelease(ctx, ref, allowPre)
	case SourceApt:
		return v.latestApt(ctx, ref)
	default:
		return "", errors.New("no version source for this source kind")
	}
}

// latestRelease resolves the newest release tag of a forge repository.
//
// A release-backed tool's version IS the tag, so this reuses the same
// GitHub paths the aqua source already uses. The registry's version_prefix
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
		return v.latestGitHubRelease(ctx, rr)
	}
}

func (v *versionResolver) latestGitHubRelease(ctx context.Context, rr releaseRef) (string, error) {
	var rel struct {
		TagName string `json:"tag_name"`
	}
	api := "https://api.github.com/repos/" + url.PathEscape(rr.Owner) + "/" + url.PathEscape(rr.Repo) + "/releases/latest"
	if err := v.getJSON(ctx, labelGitHubAPI, weburl.New(api), &rel); err != nil {
		return "", err
	}
	if rel.TagName == "" {
		return "", fmt.Errorf("%s/%s has no latest release", rr.Owner, rr.Repo)
	}
	return rel.TagName, nil
}

// latestGitLabRelease picks by version across every release, because GitLab
// marks no release as a prerelease and orders by release date
// (https://docs.gitlab.com/api/releases/#list-releases), so a back-branch
// patch released last would otherwise read as latest. A list with no
// version-shaped tag keeps GitLab's newest.
func (v *versionResolver) latestGitLabRelease(ctx context.Context, rr releaseRef, allowPre bool) (string, error) {
	type release struct {
		TagName string `json:"tag_name"`
	}
	project := url.PathEscape(rr.Owner + "/" + rr.Repo)
	rels, err := walkPages[release](ctx, v, labelGitLabAPI, func(page int) string {
		return fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/releases?per_page=%d&page=%d", project, listPageSize, page)
	})
	if err != nil {
		return "", fmt.Errorf("%s/%s on gitlab: %w", rr.Owner, rr.Repo, err)
	}
	var tags []string
	for _, r := range rels {
		if parseTagVersion(r.TagName, "") != nil {
			tags = append(tags, r.TagName)
		}
	}
	if len(tags) > 0 {
		if pick := latestTag(tags, "", allowPre); pick != "" {
			return pick, nil
		}
		return "", fmt.Errorf("%s/%s on gitlab: %w", rr.Owner, rr.Repo, errOnlyPrereleases)
	}
	if len(rels) == 0 || rels[0].TagName == "" {
		return "", fmt.Errorf("%s/%s has no releases", rr.Owner, rr.Repo)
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
	return aptPolicyCandidate(ctx, v.aptIdx, pkg)
}

// latestAqua resolves a package's latest version: the runtime's own
// release index when it publishes one; the tag list (filtered by
// version_filter/version_prefix) for github_tag versioning and for the
// http, github_content and github_archive types, whose artifact needs a
// tag and no release; else the GitHub releases/latest endpoint.
func (v *versionResolver) latestAqua(ctx context.Context, ref string, aq *AquaPackage, allowPre bool) (string, error) {
	if feed, ok := runtimeVersionFeeds[ref]; ok {
		return v.latestFromFeed(ctx, weburl.New(feed), aq, allowPre)
	}
	// The feeds read no repository field, so only the GitHub reads check one.
	owner, repo, err := aquaRepo(ref, aq)
	if err != nil {
		return "", err
	}
	if aq != nil && (aq.VersionSource == "github_tag" || aq.Type == aquaTypeHTTP || aq.Type == aquaTypeGitHubContent || aq.Type == aquaTypeGitHubArchive) {
		return v.latestGitHubTag(ctx, owner, repo, aq, allowPre)
	}
	var rel struct {
		TagName string `json:"tag_name"`
	}
	if err := v.getJSON(ctx, labelGitHubAPI, weburl.New("https://api.github.com/repos/"+owner+"/"+repo+"/releases/latest"), &rel); err != nil {
		return "", err
	}
	if rel.TagName == "" {
		return "", fmt.Errorf("no releases for %s", ref)
	}
	if aq != nil && !evalVersionFilter(aq.VersionFilter, rel.TagName, aq.VersionPrefix) {
		// Latest release fails the filter (e.g. a "latest"-named tag);
		// fall back to scanning the tag list.
		return v.latestGitHubTag(ctx, owner, repo, aq, allowPre)
	}
	return rel.TagName, nil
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
	"golang/go":   "https://go.dev/dl/?mode=json",
}

func (v *versionResolver) latestFromFeed(ctx context.Context, feedURL weburl.URL, aq *AquaPackage, allowPre bool) (string, error) {
	prefix, filter := "", ""
	if aq != nil {
		prefix, filter = aq.VersionPrefix, aq.VersionFilter
	}
	var releases []struct {
		Version string `json:"version"`
	}
	if err := v.getJSON(ctx, labelVersionFeed, feedURL, &releases); err != nil {
		return "", err
	}
	var candidates []string
	for _, r := range releases {
		if r.Version != "" && tagPasses(r.Version, prefix, filter) {
			candidates = append(candidates, r.Version)
		}
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("no version in %s passes the version filter", feedURL)
	}
	if pick := latestTag(candidates, prefix, allowPre); pick != "" {
		return pick, nil
	}
	return "", fmt.Errorf("%s: %w", feedURL, errOnlyPrereleases)
}

// listPageCap bounds a paginated version-list walk. golang/go's tag list
// needs ~6 pages before go1* tags appear; 20 covers pathological repos while
// keeping the worst-case API cost bounded.
const listPageCap = 20

// listPageSize is the largest page both GitHub and GitLab serve
// (https://docs.gitlab.com/api/rest/#pagination).
const listPageSize = 100

// walkPages decodes pages 1 to listPageCap of pageURL until a short page.
// Neither forge orders these lists by version, so a cap page still full is
// errIncompleteWalk rather than a truncated answer.
func walkPages[T any](ctx context.Context, v *versionResolver, label string, pageURL func(page int) string) ([]T, error) {
	var all []T
	for page := 1; page <= listPageCap; page++ {
		var items []T
		if err := v.getJSON(ctx, label, weburl.New(pageURL(page)), &items); err != nil {
			return nil, err
		}
		all = append(all, items...)
		if len(items) < listPageSize {
			return all, nil
		}
	}
	return nil, errIncompleteWalk
}

// latestGitHubTag returns the newest repo tag passing the package's
// version_filter and version_prefix. The GitHub tags endpoint has NO
// documented ordering (golang/go's first page is 2012-era weekly.*
// tags), so — like aqua's own version getter — this paginates,
// collects every filter-passing candidate, and picks the maximum with
// latestTag, never trusting response order.
func (v *versionResolver) latestGitHubTag(ctx context.Context, owner, repo string, aq *AquaPackage, allowPre bool) (string, error) {
	prefix := ""
	filter := ""
	if aq != nil {
		prefix = aq.VersionPrefix
		filter = aq.VersionFilter
	}
	type tag struct {
		Name string `json:"name"`
	}
	tags, err := walkPages[tag](ctx, v, labelGitHubAPI, func(page int) string {
		return fmt.Sprintf("https://api.github.com/repos/%s/%s/tags?per_page=%d&page=%d", owner, repo, listPageSize, page)
	})
	if err != nil {
		return "", fmt.Errorf("tags of the package's repository: %w", err)
	}
	var candidates []string
	for _, t := range tags {
		if tagPasses(t.Name, prefix, filter) {
			candidates = append(candidates, t.Name)
		}
	}
	if len(candidates) == 0 {
		return "", errors.New("no tag of the package's repository passes the version filter")
	}
	if pick := latestTag(candidates, prefix, allowPre); pick != "" {
		return pick, nil
	}
	return "", fmt.Errorf("tags of the package's repository: %w", errOnlyPrereleases)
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

func parseTagVersion(tag, prefix string) *goversion.Version {
	s := trimTagPrefix(tag, prefix)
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

func (v *versionResolver) latestNpm(ctx context.Context, pkg string) (string, error) {
	// The dist-tag endpoint, never the full packument (/{pkg}), which lists
	// every version and overflows the response cap (typescript's is >4 MiB).
	var doc struct {
		Version string `json:"version"`
	}
	if err := v.getJSON(ctx, labelRegistry, weburl.New("https://registry.npmjs.org/"+url.PathEscape(pkg)+"/latest"), &doc); err != nil {
		return "", err
	}
	if doc.Version == "" {
		return "", fmt.Errorf("npm package %q has no latest version", pkg)
	}
	return doc.Version, nil
}

// latestPyPI reads info.version from PyPI's JSON for pkg. The document also
// holds every release's files, several MiB for a busy package, and info
// comes first, so the read stops after it, under versionResponseCap.
func (v *versionResolver) latestPyPI(ctx context.Context, pkg string) (string, error) {
	u := weburl.New("https://pypi.org/pypi/" + url.PathEscape(pkg) + "/json")
	ctx, cancel := context.WithTimeout(ctx, versionLookupBudget)
	defer cancel()
	version, err := httpclient.Do(ctx, func(ctx context.Context) (string, error) {
		return v.pypiVersionOnce(ctx, u)
	}, httpclient.WithMaxAttempts(3), httpclient.WithLabel(labelRegistry), httpclient.WithLogger(v.log),
		httpclient.WithRateLimitRetry(httpclient.RetryAfterCap))
	if err != nil {
		return "", requestError(hostRequest(u), err)
	}
	if version == "" {
		return "", fmt.Errorf("pypi package %q has no version", pkg)
	}
	return version, nil
}

// pypiVersionOnce is one attempt, whose error latestPyPI renders. A status
// keeps its Retry-After for httpclient.Do, and a failure a retry cannot
// change is Permanent, as GetBytes leaves a body read unretried.
func (v *versionResolver) pypiVersionOnce(ctx context.Context, u weburl.URL) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Raw(), http.NoBody)
	if err != nil {
		return "", httpclient.Permanent(err)
	}
	res, err := v.client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if statusErr := httpclient.CheckStatus(res); statusErr != nil {
		return "", retryAfterError{err: statusErr, wait: httpclient.ParseRetryAfter(res.Header.Get("Retry-After"))}
	}
	body := &countingReader{r: io.LimitReader(res.Body, versionResponseCap)}
	version, err := infoVersion(body)
	switch {
	case body.err != nil:
		return "", httpclient.Permanent(body.err)
	case err != nil && body.n >= versionResponseCap:
		// info was not in the first versionResponseCap bytes, which a retry
		// does not change.
		return "", weburl.Fixed(fmt.Sprintf("no info in the first %d bytes", versionResponseCap), httpclient.NewResponseTooLargeError(versionResponseCap))
	case err != nil:
		return "", httpclient.Permanent(weburl.Fixed("response is not the expected JSON", ErrUpstream))
	}
	return version, nil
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

// errInfoRead stops infoVersion's walk once the info member is decoded.
var errInfoRead = errors.New("info read")

// infoVersion walks a JSON object to its "info" member and returns that
// member's "version", reading no further.
func infoVersion(r io.Reader) (string, error) {
	dec := jsonx.NewDecoder(r, 0)
	var version string
	err := dec.Object(func(key string) error {
		if key != "info" {
			return dec.Skip()
		}
		var info struct {
			Version string `json:"version"`
		}
		if err := dec.Decode(&info); err != nil {
			return err
		}
		version = info.Version
		return errInfoRead
	})
	if err != nil && !errors.Is(err, errInfoRead) {
		return "", err
	}
	return version, nil
}

func (v *versionResolver) latestCrate(ctx context.Context, name string) (string, error) {
	var doc struct {
		Crate struct {
			MaxStable string `json:"max_stable_version"`
			Newest    string `json:"newest_version"`
		} `json:"crate"`
	}
	if err := v.getJSON(ctx, labelRegistry, weburl.New("https://crates.io/api/v1/crates/"+url.PathEscape(name)), &doc); err != nil {
		return "", err
	}
	if doc.Crate.MaxStable != "" {
		return doc.Crate.MaxStable, nil
	}
	if doc.Crate.Newest != "" {
		return doc.Crate.Newest, nil
	}
	return "", fmt.Errorf("crate %q has no versions", name)
}

// latestGoModule resolves a go: package path to the latest version of the
// longest path prefix the Go module proxy knows as a module. It reads the
// proxy's metadata only, so unlike the go command it does not check that the
// module provides the package.
func (v *versionResolver) latestGoModule(ctx context.Context, pkgPath string, allowPre bool) (string, error) {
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
		ver, found, err := v.latestModuleVersion(ctx, mod, allowPre)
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

// latestModuleVersion reads one module's latest version from the proxy;
// found is false when the proxy has no such module.
func (v *versionResolver) latestModuleVersion(ctx context.Context, modPath string, allowPre bool) (version string, found bool, err error) {
	// EscapePath refuses a prefix that is not a module path, which names none.
	esc, err := module.EscapePath(modPath)
	if err != nil {
		return "", false, nil
	}
	l := &moduleLookup{v: v, path: modPath, base: "https://proxy.golang.org/" + esc + "/@", mods: map[string][]byte{}}
	return l.latest(ctx, allowPre)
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

func (l *moduleLookup) latest(ctx context.Context, allowPre bool) (version string, found bool, err error) {
	candidates, found, err := l.candidates(ctx)
	if err != nil || !found {
		return "", false, err
	}
	// Retractions only remove versions, so no go.mod can give the row a
	// version the candidates lack.
	if highestModuleVersion(candidates, allowPre) == "" {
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
	pick := highestModuleVersion(eligible, allowPre)
	if pick == "" {
		return "", false, l.refusal(errOnlyPrereleases)
	}
	if err := l.checkPick(ctx, pick); err != nil {
		return "", false, err
	}
	return pick, true, nil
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

// Labels name a lookup in httpclient's log lines (its operation attribute).
const (
	labelGitHubAPI   = "github api"
	labelGitLabAPI   = "gitlab api"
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
	if h, ok := u.Hostname(); ok {
		return h + " request"
	}
	return "request"
}
