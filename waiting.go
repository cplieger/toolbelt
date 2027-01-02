package toolbelt

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/toolbelt/v3/internal/verdict"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
	goversion "github.com/hashicorp/go-version"
	"golang.org/x/mod/module"
)

// Which version an update takes while Manifest.MinReleaseAgeDays holds new ones
// back, and since when a version has been out.

// maxReleaseAgeDays is a year: past it the setting is a pin by another name.
const maxReleaseAgeDays = 365

const day = 24 * time.Hour

// offer is one version a source lists. out is when it came out by the source's
// own clock, zero where the source does not say or lets the maker write it.
type offer struct {
	out time.Time
	// made is when a forge published it, which its files may have changed since;
	// zero for a registry, whose versions have an order of their own.
	made    time.Time
	version string
	// withdrawn is a version its maker took back or warns against.
	withdrawn bool
}

// decision is the version an update takes and the newer one that waits.
type decision struct {
	// since is when waiting came out, or was first seen.
	since time.Time
	take  string
	// waiting is the version the wait of age holds back.
	waiting string
	passed  passedOver
	age     time.Duration
	// seen is the version to remember until the next update: it waits, and by
	// then its source may no longer say since when.
	seen offer
	// undated marks a version taken although nobody knows how old it is.
	undated bool
	// pre says that prereleases counted.
	pre bool
}

// takesPrereleases is t's own word, else what the last lookup made of its
// version, else what the version reads as.
func (d *decision) takesPrereleases(t *Tool, aq *AquaPackage) bool {
	switch {
	case t.Prereleases != nil:
		return *t.Prereleases
	case d.take != "":
		return d.pre
	}
	return onPrerelease(t, aq)
}

// errTooYoung is a first install that finds no version old enough.
var errTooYoung = errors.New("no version has been out long enough")

// releaseAge is m's wait for a new version.
func (m *Manifest) releaseAge() time.Duration { return time.Duration(m.MinReleaseAgeDays) * day }

// updateAge is the wait of an update, none for a tool a person named.
func (m *Manifest) updateAge(explicit bool) time.Duration {
	if explicit {
		return 0
	}
	return m.releaseAge()
}

func validateReleaseAge(days int) error {
	if days < 0 || days > maxReleaseAgeDays {
		return fmt.Errorf("min_release_age_days must be 0 to %d", maxReleaseAgeDays)
	}
	return nil
}

// offerQuery is what an update asks a source for.
type offerQuery struct {
	// cutoff is the moment a version must be out before to be taken now.
	cutoff time.Time
	aq     *AquaPackage
	hints  *ReleaseHints
	source string
	newest string
	// row is the row's version, "" for a first install.
	row string
	// seen is decision.seen's version of the last update.
	seen     string
	by       ordering
	allowPre bool
}

// Choose is Latest held back by age, and remembers its answer for Cached: the
// newest version if it has been out that long, else the highest one below it
// that has. seen is what the last call for this row answered in decision.seen.
func (v *versionResolver) Choose(ctx context.Context, t *Tool, aq *AquaPackage, age time.Duration, seen offer) (decision, error) {
	latest, err := v.latest(ctx, t, aq)
	if err != nil {
		return decision{}, err
	}
	d := latest
	if age > 0 && latest.take != t.Version && !strings.HasPrefix(t.Source, SourceApt+":") {
		if d, err = v.hold(ctx, t, aq, latest.take, latest.pre, age, seen); err != nil {
			return decision{}, err
		}
	}
	d.age, d.pre, d.passed = age, latest.pre, latest.passed
	if over := d.passed; over.version != "" {
		v.log.Warn("tools.version.file_missing", "detail", "The newest release has no file for this machine, so an older version counts as the newest.", "source", t.Source, "release", over.version, "file", over.file, "version", latest.take)
	}
	v.mu.Lock()
	v.cache[toolLatestKey(t, aq)] = d
	if t.Version == "" {
		installed := *t // the row as its first installation leaves it
		installed.Version = d.take
		v.cache[toolLatestKey(&installed, aq)] = d
	}
	v.mu.Unlock()
	return d, nil
}

// hold is Choose for a newest version other than the row's; pre says whether
// prereleases count.
func (v *versionResolver) hold(ctx context.Context, t *Tool, aq *AquaPackage, newest string, pre bool, age time.Duration, seen offer) (decision, error) {
	ctx, cancel := context.WithTimeout(ctx, latestResolutionBudget)
	defer cancel()
	now := time.Now()
	by := orderOf(t.Source, aq)
	by.odd = !pre && by.prerelease(newest)
	if seen.out.After(now) || !pre && !by.odd && by.prerelease(seen.version) {
		// The clock was set back, or the tool took prereleases then.
		seen = offer{}
	}
	q := &offerQuery{source: t.Source, aq: aq, hints: t.Release, allowPre: pre, newest: newest, row: t.Version, seen: seen.version, by: by, cutoff: now.Add(-age)}
	offers, err := v.offers(ctx, q)
	if err != nil {
		return decision{}, fmt.Errorf("since when its versions are out: %w", err)
	}
	if t.Prereleases == nil && !rollingBuild.MatchString(newest) {
		offers = slices.DeleteFunc(offers, func(o offer) bool { return rollingBuild.MatchString(o.version) })
	}
	d, err := choose(newest, t.Version, by, offers, age, seen, now)
	if err != nil || d.take == newest || d.take == t.Version || by.find(offers, d.take) >= 0 {
		return d, err
	}
	listed, err := v.stillListed(ctx, q, d.take)
	if err != nil {
		return decision{}, fmt.Errorf("whether %s is still offered: %w", d.take, err)
	}
	if !listed {
		return choose(newest, t.Version, by, offers, age, offer{}, now)
	}
	return d, nil
}

// choose is hold over what the source answered. A row never goes back because
// of the wait, only because its maker names an older version as the newest.
func choose(newest, row string, by ordering, offers []offer, age time.Duration, seen offer, now time.Time) (decision, error) {
	i := by.find(offers, newest)
	if i < 0 || offers[i].out.IsZero() {
		return chooseBySight(newest, row, by, age, seen, now), nil
	}
	if !now.Before(offers[i].out.Add(age)) {
		return decision{take: newest}, nil
	}
	d := decision{take: row, waiting: newest, since: offers[i].out}
	best := offer{version: row}
	if j := by.find(offers, row); j >= 0 {
		best = offers[j]
	}
	for _, o := range offers {
		old := !o.withdrawn && !o.out.IsZero() && !now.Before(o.out.Add(age))
		if old && by.above(&offers[i], &o) && (best.version == "" || by.above(&o, &best)) {
			best, d.take = o, o.version
		}
	}
	switch d.take {
	case "":
		return d, fmt.Errorf("%w: %s is out since %s. Name a version, or lower min_release_age_days", errTooYoung, newest, clock(offers[i].out))
	case row:
		d.seen = by.firstDue(offers, &offers[i], &best)
	}
	return d, nil
}

// chooseBySight is choose where nobody but the maker says when newest came out:
// its wait begins now, and the version that has waited its time is taken even
// when a newer one has followed, so a tool with a release a day still moves.
func chooseBySight(newest, row string, by ordering, age time.Duration, seen offer, now time.Time) decision {
	if row == "" {
		return decision{take: newest, undated: true}
	}
	// Above the row, unless the row is above newest: a tag that the maker calls no
	// version, or one taken back.
	between := by.higher(newest, seen.version) && (by.higher(seen.version, row) || by.higher(row, newest))
	if seen.version == "" || seen.version != newest && !between {
		seen = offer{version: newest, out: now}
	}
	if now.Before(seen.out.Add(age)) {
		return decision{take: row, waiting: seen.version, since: seen.out, seen: seen}
	}
	d := decision{take: seen.version}
	if seen.version != newest {
		d.seen = offer{version: newest, out: now}
		d.waiting, d.since = newest, now
	}
	return d
}

// ordering compares the versions of one source.
type ordering struct {
	prefix string
	python bool
	// odd is a maker whose finished versions read as prereleases, such as
	// 4.7.2-stable or 3.8a: the forge's own mark and the dates decide there.
	odd bool
}

func orderOf(source string, aq *AquaPackage) ordering {
	by := ordering{python: strings.HasPrefix(source, SourcePip+":")}
	if aq != nil {
		by.prefix = aq.VersionPrefix
	}
	return by
}

func (by ordering) parse(version string) *goversion.Version {
	if by.python {
		version = pythonTag(version)
	}
	return parseTagVersion(version, by.prefix)
}

func (by ordering) prerelease(version string) bool {
	if by.python {
		version = pythonTag(version)
	}
	return isPrereleaseTag(version, by.prefix)
}

// rollingBuild matches a build made from every change, which nobody gets in
// place of a version that waits without having asked for it.
var rollingBuild = regexp.MustCompile(`(?i)nightly|canary|snapshot|experimental|insiders|[.-]dev`)

// find is the place of version in offers, -1 for none. Python writes one version
// in several ways: 1.37 is 1.37.0.
func (by ordering) find(offers []offer, version string) int {
	i := slices.IndexFunc(offers, func(o offer) bool { return o.version == version })
	if ver := by.parse(version); i < 0 && by.python && ver != nil {
		i = slices.IndexFunc(offers, func(o offer) bool {
			other := by.parse(o.version)
			return other != nil && other.Equal(ver)
		})
	}
	return i
}

// higher reports whether a is a higher version than b. One that parses as no
// version is neither higher nor lower than another.
func (by ordering) higher(a, b string) bool {
	av, bv := by.parse(a), by.parse(b)
	return av != nil && bv != nil && av.GreaterThan(bv)
}

// above is higher, but for two prereleases of the same number on a forge, where
// the one published later counts: makers name builds by a commit.
func (by ordering) above(a, b *offer) bool {
	av, bv := by.parse(a.version), by.parse(b.version)
	if av == nil || bv == nil {
		return false
	}
	dated := by.odd || av.Prerelease() != "" && bv.Prerelease() != ""
	if dated && !a.made.IsZero() && !b.made.IsZero() && av.Core().Equal(bv.Core()) {
		return a.made.After(b.made)
	}
	return av.GreaterThan(bv)
}

// firstDue is the version above row, up to newest, that will be old enough
// first. It is remembered, since a forge's list may end before it by then.
func (by ordering) firstDue(offers []offer, newest, row *offer) offer {
	first := offer{version: newest.version, out: newest.out}
	for _, o := range offers {
		if !o.withdrawn && !o.out.IsZero() && o.out.Before(first.out) && by.above(newest, &o) && by.above(&o, row) {
			first = offer{version: o.version, out: o.out}
		}
	}
	return first
}

// clock writes a moment for a person.
func clock(at time.Time) string { return at.UTC().Format("2006-01-02 15:04 UTC") }

// offers lists the versions of q.source that a row may take, with the time each
// came out: finished ones, or with allowPre all of them. newest is among them
// unless the source gives no time that its maker cannot write, as for a tag, a
// commit or go.dev's index. A forge's list is read until it holds one out before
// cutoff.
func (v *versionResolver) offers(ctx context.Context, q *offerQuery) ([]offer, error) {
	kind, ref, _ := strings.Cut(q.source, ":")
	var all []offer
	var err error
	switch kind {
	case SourceNpm:
		all, err = streamJSON(ctx, v, weburl.New("https://registry.npmjs.org/"+url.PathEscape(ref)), releaseListCap, npmOffers)
	case SourcePip:
		all, err = streamJSON(ctx, v, pypiURL(ref), releaseListCap, func(r io.Reader) ([]offer, error) {
			doc, derr := readPyPI(r, true)
			return doc.releases, derr
		})
	case SourceCargo:
		all, err = v.crateOffers(ctx, ref)
	case SourceRelease:
		rr, perr := parseReleaseRef(ref)
		if perr != nil {
			return nil, perr
		}
		all, err = v.forgeOffers(ctx, rr, q)
	case SourceAqua:
		if ref == "nodejs/node" {
			all, err = v.nodeOffers(ctx)
		} else if owner, repo, rerr := aquaRepo(ref, q.aq); rerr == nil && !fromTags(ref, q.aq) {
			all, err = v.forgeOffers(ctx, releaseRef{Host: releaseHostGitHub, Path: owner + "/" + repo}, q)
		}
	}
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(o offer) bool {
		return !q.allowPre && !q.by.odd && o.version != q.newest && q.by.prerelease(o.version)
	}), nil
}

// stillListed reports whether q.source, which says of no version since when it
// is out, still offers version: a maker may have retracted it or taken its tag
// back while it waited.
func (v *versionResolver) stillListed(ctx context.Context, q *offerQuery, version string) (bool, error) {
	kind, ref, _ := strings.Cut(q.source, ":")
	var versions []string
	var err error
	switch {
	case kind == SourceGo && module.IsPseudoVersion(version):
		// A commit, which no list names.
		return true, nil
	case kind == SourceGo:
		_, err = v.goModuleVersion(ctx, ref, func(all []string) string {
			if slices.Contains(all, version) {
				return version
			}
			return ""
		})
		if verdict.Is(err, errNoRelease) || verdict.Is(err, errAllRetracted) || verdict.Is(err, errModuleRenamed) || verdict.Is(err, errModuleDirectives) {
			return false, nil
		}
		return err == nil, err
	case ref == golangGo:
		versions, err = v.feedVersions(ctx, weburl.New(runtimeVersionFeeds[ref]+allGoVersions), q.aq, q.allowPre)
	case kind == SourceAqua:
		return v.stillTagged(ctx, ref, q, version)
	}
	return slices.Contains(versions, version), err
}

// stillTagged is stillListed for a repository.
func (v *versionResolver) stillTagged(ctx context.Context, ref string, q *offerQuery, version string) (bool, error) {
	owner, repo, err := aquaRepo(ref, q.aq)
	if err != nil {
		return false, err
	}
	gone := false
	if tagIsEnough(q.aq) {
		// A release's tag need not look like a version, which the tags are read by.
		_, _, rerr := v.forges.github.releaseByTag(ctx, owner+"/"+repo, version)
		if rerr == nil {
			return true, nil
		}
		failed, ok := rerr.(*forgeReadError)
		gone = ok && failed.missing
	}
	versions, err := v.taggedVersions(ctx, owner, repo, q.aq, q.allowPre)
	if gone && errors.Is(err, errListPastCap) {
		return false, nil // the next version waits in its place, and not for ever
	}
	return slices.Contains(versions, version), err
}

// fromTags reports whether ref's versions can come from a list that gives no time:
// a repository's tags, or a feed of its own.
func fromTags(ref string, aq *AquaPackage) bool {
	_, feed := runtimeVersionFeeds[ref]
	return feed || tagIsEnough(aq) || aq != nil && aq.VersionSource == "github_tag"
}

// forgeOffers lists a repository's releases.
func (v *versionResolver) forgeOffers(ctx context.Context, rr releaseRef, q *offerQuery) ([]offer, error) {
	l := &releaseList{q: q, host: rr.Host}
	f := v.forges.of(rr.Host)
	if err := l.walk(ctx, f, rr.Path); err != nil {
		return nil, err
	}
	// Older than what was read, or a tag without a release. The row's date counts
	// only among builds of one version.
	missed := []string{q.newest, q.seen}
	if q.by.odd || q.by.prerelease(q.row) {
		missed = append(missed, q.row)
	}
	for _, tag := range missed {
		if tag == "" || slices.ContainsFunc(l.offers, func(o offer) bool { return o.version == tag }) {
			continue
		}
		rel, _, err := f.releaseByTag(ctx, rr.Path, tag)
		if failed, ok := err.(*forgeReadError); ok && failed.missing {
			continue
		}
		if err != nil {
			return nil, err
		}
		l.add([]forgeapi.Release{rel})
	}
	return l.offers, nil
}

// releaseList gathers the releases that answer q.
type releaseList struct {
	q      *offerQuery
	host   string
	offers []offer
	// aged is set by the first release that is old enough, passed by the row's.
	aged, passed bool
}

// walk reads the releases of the repository at path. GitLab's are read whole,
// as latestGitLabRelease does.
func (l *releaseList) walk(ctx context.Context, f *forge, path string) error {
	if l.host != releaseHostGitLab {
		return f.newestReleases(ctx, path, olderReleasePages, l.add)
	}
	rels, err := f.releases(ctx, path)
	l.add(rels)
	return err
}

// add takes the releases of a page. The walk has enough once one is old enough
// and not below the row, since a repair of an older line may stand before it, or
// once it is past the row too, below which everything old enough lies then.
func (l *releaseList) add(rels []forgeapi.Release) (enough bool) {
	row := offer{version: l.q.row}
	for i := range rels {
		r := &rels[i]
		file, ok := l.q.file(r)
		if r.TagName != l.q.newest && r.TagName != l.q.row && (!ok || !l.q.offered(r)) {
			continue
		}
		o := offer{version: r.TagName, out: releasedAt(r, l.host, file), made: r.PublishedAt}
		l.offers = append(l.offers, o)
		old := !o.out.IsZero() && !o.out.After(l.q.cutoff)
		enough = enough || old && !l.q.by.above(&row, &o)
		l.aged, l.passed = l.aged || old, l.passed || o.version == row.version
	}
	return enough || l.aged && l.passed
}

// offered reports whether an update may take r while newest waits, if it has the
// file. A tag of another product of the repository is left out, as
// takesPrerelease does.
func (q *offerQuery) offered(r *forgeapi.Release) bool {
	prefix, filter := "", ""
	if q.aq != nil {
		prefix, filter = q.aq.VersionPrefix, q.aq.VersionFilter
	}
	if r.Prerelease || !q.by.odd && isPrereleaseTag(r.TagName, prefix) {
		return q.allowPre && takesPrerelease(r, q.newest, q.aq)
	}
	return !r.Draft && r.TagName != "" && tagPasses(r.TagName, prefix, filter) && tagWords(r.TagName) == tagWords(q.newest)
}

// file is the file of r that an install on this machine takes, "" for a
// definition that downloads none of its files. ok is false for a release that
// lacks it.
func (q *offerQuery) file(r *forgeapi.Release) (name string, ok bool) {
	if q.aq != nil {
		return assetOf(r, q.aq)
	}
	names := make([]string, 0, len(r.Assets))
	for i := range r.Assets {
		names = append(names, r.Assets[i].Name)
	}
	pick, err := chooseReleaseAssetWithHints(names, "", runtime.GOARCH, q.hints)
	return pick.Asset, err == nil
}

// releasedAt is when r came out, or when file, the one an install takes, was
// replaced. GitLab lets a maker write released_at, so the later of it and
// created_at counts there.
func releasedAt(r *forgeapi.Release, host, file string) time.Time {
	at := r.PublishedAt
	if host == releaseHostGitLab && r.CreatedAt.After(at) {
		at = r.CreatedAt
	}
	for i := range r.Assets {
		if a := &r.Assets[i]; a.Name == file && a.UpdatedAt.After(at) {
			at = a.UpdatedAt
		}
	}
	return at
}

// nodeOffers reads the day each version of Node came out from its own index. A
// day counts from its end.
func (v *versionResolver) nodeOffers(ctx context.Context) ([]offer, error) {
	var rows []struct {
		Version string `json:"version"`
		Date    string `json:"date"`
	}
	if err := v.getJSON(ctx, labelVersionFeed, weburl.New(runtimeVersionFeeds["nodejs/node"]), &rows); err != nil {
		return nil, err
	}
	out := make([]offer, 0, len(rows))
	for _, r := range rows {
		o := offer{version: r.Version}
		if at, err := time.Parse(time.DateOnly, r.Date); err == nil {
			o.out = at.Add(day)
		}
		out = append(out, o)
	}
	return out, nil
}

func (v *versionResolver) crateOffers(ctx context.Context, name string) ([]offer, error) {
	var doc struct {
		Versions []struct {
			CreatedAt time.Time `json:"created_at"`
			Num       string    `json:"num"`
			Yanked    bool      `json:"yanked"`
		} `json:"versions"`
	}
	if err := v.getJSON(ctx, labelRegistry, weburl.New("https://crates.io/api/v1/crates/"+url.PathEscape(name)), &doc); err != nil {
		return nil, err
	}
	out := make([]offer, 0, len(doc.Versions))
	for _, r := range doc.Versions {
		out = append(out, offer{version: r.Num, out: r.CreatedAt, withdrawn: r.Yanked})
	}
	return out, nil
}

// npmOffers reads a package's whole document
// (https://github.com/npm/registry/blob/main/docs/responses/package-metadata.md),
// whose "time" also holds versions that are gone and two entries that are none.
func npmOffers(r io.Reader) ([]offer, error) {
	dec := jsontext.NewDecoder(r)
	deprecated := map[string]bool{}
	times := map[string]time.Time{}
	err := eachMember(dec, func(key string) error {
		switch key {
		case "versions":
			return eachMember(dec, func(version string) error {
				var v struct {
					Deprecated any `json:"deprecated"`
				}
				if err := jsonv2.UnmarshalDecode(dec, &v); err != nil {
					return err
				}
				// The field is a text, and false or "" where a maker took it back.
				deprecated[version] = v.Deprecated != nil && v.Deprecated != false && v.Deprecated != ""
				return nil
			})
		case "time":
			return jsonv2.UnmarshalDecode(dec, &times)
		}
		return dec.SkipValue()
	})
	if err != nil {
		return nil, err
	}
	out := make([]offer, 0, len(deprecated))
	for version, bad := range deprecated {
		if systemBuild.MatchString(version) {
			continue
		}
		out = append(out, offer{version: version, out: times[version], withdrawn: bad})
	}
	return out, nil
}

// updateTarget is the version name's row takes when it has none, and the one an
// update brings it to after holding new versions back for age.
func (e *Engine) updateTarget(ctx context.Context, name string, t *Tool, age time.Duration) (decision, error) {
	if held := e.cat().heldVersion(name, t); held != "" {
		return decision{take: held}, nil
	}
	st, err := e.store.State()
	if err != nil {
		return decision{}, err
	}
	var seen offer
	if was := st.Tools[name].Seen; was.Source == t.Source {
		seen = offer{version: was.Version, out: was.Since}
	}
	d, err := e.versions.Choose(ctx, t, e.aquaDef(t.Source), age, seen)
	if err != nil || d.seen == seen {
		return d, err
	}
	return d, e.store.MutateState(func(s *State) {
		row := s.Tools[name]
		row.Seen = SeenVersion{}
		if d.seen.version != "" {
			row.Seen = SeenVersion{Version: d.seen.version, Since: d.seen.out, Source: t.Source}
		}
		s.Tools[name] = row
	})
}

// tell writes what was passed over and what waits for age into a job's output.
func (d *decision) tell(name string, age time.Duration, output func(string)) {
	if d.passed.version != "" {
		output(fmt.Sprintf("%s: %s has no file %s, so an older version counts as the newest", name, d.passed.version, d.passed.file))
	}
	if d.waiting != "" {
		output(fmt.Sprintf("%s: %s waits until %s", name, d.waiting, clock(d.since.Add(age))))
	}
}

// firstVersion is the version a tool is first installed at. It logs, since an
// Add asks before there is a job.
func (e *Engine) firstVersion(ctx context.Context, name string, t *Tool) (string, error) {
	m, err := e.store.LoadManifest()
	if err != nil {
		return "", err
	}
	d, err := e.updateTarget(ctx, name, t, m.releaseAge())
	if err != nil {
		return "", fmt.Errorf("resolve latest version: %w", err)
	}
	if d.undated {
		e.log.Warn("tools.version.age_unknown", "detail", "A version is chosen for a first installation although its source does not say since when it is out.", "tool", name, "version", d.take)
	}
	return d.take, nil
}

// partsWithin is how long after a version its maker may publish what it needs.
// A package that is one name for one binary a platform, such as Biome's, took
// up to two hours.
const partsWithin = 6 * time.Hour

// dependencyCutoff is the moment after which nothing that t brings along may
// have been published, zero for no limit: the wait's, or partsWithin after t's
// own version where that is later, since nothing older may exist that it works
// with.
func (e *Engine) dependencyCutoff(ctx context.Context, t *Tool) (time.Time, error) {
	m, err := e.store.LoadManifest()
	if err != nil || m.MinReleaseAgeDays == 0 {
		return time.Time{}, err
	}
	now := time.Now()
	cutoff := now.Add(-m.releaseAge())
	by := orderOf(t.Source, nil)
	offers, err := e.versions.offers(ctx, &offerQuery{source: t.Source, allowPre: true, newest: t.Version, by: by})
	if err != nil && !isNotFound(err) {
		return time.Time{}, fmt.Errorf("since when %s is out: %w", t.Version, err)
	}
	// A registry of the operator's own may have a version that the public one does
	// not know.
	if i := by.find(offers, t.Version); i >= 0 && offers[i].out.Add(partsWithin).After(cutoff) {
		cutoff = offers[i].out.Add(partsWithin)
	}
	if !cutoff.Before(now) {
		return time.Time{}, nil
	}
	return cutoff.UTC().Truncate(time.Second), nil
}

// Settings are the choices in tools.json that hold for every tool.
type Settings struct {
	// MinReleaseAgeDays is Manifest.MinReleaseAgeDays.
	MinReleaseAgeDays Count `json:"min_release_age_days"`
}

// Settings reads the choices that hold for every tool.
func (e *Engine) Settings() (Settings, error) {
	m, err := e.store.LoadManifest()
	if err != nil {
		return Settings{}, err
	}
	return Settings{MinReleaseAgeDays: Count(m.MinReleaseAgeDays)}, nil
}

// SetSettings writes s to tools.json. It takes effect at the next update and
// starts no job.
func (e *Engine) SetSettings(s Settings) error {
	done, err := e.admit()
	if err != nil {
		return err
	}
	defer done()
	if bad := validateReleaseAge(int(s.MinReleaseAgeDays)); bad != nil {
		return bad
	}
	return e.store.MutateManifest(func(m *Manifest) error {
		m.MinReleaseAgeDays = int(s.MinReleaseAgeDays)
		return nil
	})
}
