package toolbelt

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
	goversion "github.com/hashicorp/go-version"
)

// Which version an update takes while Manifest.MinReleaseAgeDays holds new ones
// back, and since when a version has been out.

// maxReleaseAgeDays is a year: past it the setting is a pin by another name.
const maxReleaseAgeDays = 365

const day = 24 * time.Hour

// offer is one version a source lists. out is when it came out by the source's
// own clock, zero where the source does not say or lets the maker write it.
type offer struct {
	out     time.Time
	version string
	// withdrawn is a version its maker took back or warns against.
	withdrawn bool
}

// decision is the version an update takes and the newer one that waits.
type decision struct {
	until   time.Time
	take    string
	waiting string
	// seen is the version whose wait began when the engine first saw it.
	seen offer
	// undated marks a version taken although nobody knows how old it is.
	undated bool
}

// errTooYoung is a first install that finds no version old enough.
var errTooYoung = errors.New("no version has been out long enough")

// releaseAge is m's wait for a new version.
func (m *Manifest) releaseAge() time.Duration { return time.Duration(m.MinReleaseAgeDays) * day }

// updateAge is the wait of an update, none for a person who asked for one tool.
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

// Choose is Latest held back by age: the newest version if it has been out that
// long, else the highest one below it that has. seen is what the last call for
// this row answered in decision.seen.
func (v *versionResolver) Choose(ctx context.Context, t *Tool, aq *AquaPackage, age time.Duration, seen offer) (decision, error) {
	newest, err := v.Latest(ctx, t, aq)
	if err != nil || age <= 0 || newest == t.Version || strings.HasPrefix(t.Source, SourceApt+":") {
		return decision{take: newest}, err
	}
	ctx, cancel := context.WithTimeout(ctx, latestResolutionBudget)
	defer cancel()
	now := time.Now()
	offers, err := v.offers(ctx, t.Source, t.Prereleases, aq, newest, now.Add(-age))
	if err != nil {
		return decision{}, fmt.Errorf("since when its versions are out: %w", err)
	}
	d, err := choose(newest, t.Version, orderOf(t.Source, aq), offers, age, seen, now)
	if err != nil {
		return decision{}, err
	}
	v.mu.Lock()
	v.cache[toolLatestKey(t, aq)] = d
	v.mu.Unlock()
	return d, nil
}

// choose is Choose over what the source answered. A row never goes back because
// of the wait, only because its maker names an older version as the newest.
func choose(newest, row string, by ordering, offers []offer, age time.Duration, seen offer, now time.Time) (decision, error) {
	i := slices.IndexFunc(offers, func(o offer) bool { return o.version == newest })
	if i < 0 || offers[i].out.IsZero() {
		return chooseBySight(newest, row, by, age, seen, now), nil
	}
	until := offers[i].out.Add(age)
	if !now.Before(until) {
		return decision{take: newest}, nil
	}
	d := decision{take: row, waiting: newest, until: until}
	best := offer{version: row}
	for _, o := range offers {
		old := !o.withdrawn && !o.out.IsZero() && !now.Before(o.out.Add(age))
		if old && by.above(&offers[i], &o) && (best.version == "" || by.above(&o, &best)) {
			best, d.take = o, o.version
		}
	}
	if d.take == "" {
		return d, fmt.Errorf("%w: %s is out since %s. Name a version, or lower min_release_age_days", errTooYoung, newest, clock(offers[i].out))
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
	between := by.higher(newest, seen.version) && by.higher(seen.version, row)
	if seen.version == "" || seen.version != newest && !between {
		seen = offer{version: newest, out: now}
	}
	until := seen.out.Add(age)
	if now.Before(until) {
		return decision{take: row, waiting: seen.version, until: until, seen: seen}
	}
	d := decision{take: seen.version}
	if seen.version != newest {
		d.seen = offer{version: newest, out: now}
		d.waiting, d.until = newest, now.Add(age)
	}
	return d
}

// ordering compares the versions of one source.
type ordering struct {
	prefix string
	python bool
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

// higher reports whether a is a higher version than b. One that parses as no
// version is neither higher nor lower than another.
func (by ordering) higher(a, b string) bool {
	av, bv := by.parse(a), by.parse(b)
	return av != nil && bv != nil && av.GreaterThan(bv)
}

// above is higher, but for two prereleases of the same number, where the later
// one counts: makers name builds by a commit.
func (by ordering) above(a, b *offer) bool {
	av, bv := by.parse(a.version), by.parse(b.version)
	if av == nil || bv == nil {
		return false
	}
	if av.Prerelease() != "" && bv.Prerelease() != "" && !a.out.IsZero() && !b.out.IsZero() && av.Core().Equal(bv.Core()) {
		return a.out.After(b.out)
	}
	return av.GreaterThan(bv)
}

// clock writes a moment for a person.
func clock(at time.Time) string { return at.UTC().Format("2006-01-02 15:04 UTC") }

// offers lists the versions of source that a row may take, with the time each
// came out: finished ones, or with allowPre all of them. newest is among them
// unless the source gives no time that its maker cannot write, as for a tag, a
// commit or go.dev's index. A forge's list is read until it holds one out before
// cutoff.
func (v *versionResolver) offers(ctx context.Context, source string, allowPre bool, aq *AquaPackage, newest string, cutoff time.Time) ([]offer, error) {
	kind, ref, _ := strings.Cut(source, ":")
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
		all, err = v.forgeOffers(ctx, rr, nil, newest, allowPre, cutoff)
	case SourceAqua:
		if ref == "nodejs/node" {
			all, err = v.nodeOffers(ctx)
		} else if owner, repo, rerr := aquaRepo(ref, aq); rerr == nil && !fromTags(ref, aq) {
			all, err = v.forgeOffers(ctx, releaseRef{Host: releaseHostGitHub, Path: owner + "/" + repo}, aq, newest, allowPre, cutoff)
		}
	}
	if err != nil {
		return nil, err
	}
	by := orderOf(source, aq)
	return slices.DeleteFunc(all, func(o offer) bool {
		ver := by.parse(o.version)
		return !allowPre && o.version != newest && ver != nil && ver.Prerelease() != "" && !isoDateVersion.MatchString(trimTagPrefix(o.version, by.prefix))
	}), nil
}

// fromTags reports whether latestAqua reads ref's versions from a list that
// gives no time: a repository's tags, or a feed of its own.
func fromTags(ref string, aq *AquaPackage) bool {
	_, feed := runtimeVersionFeeds[ref]
	return feed || aq != nil && (aq.VersionSource == "github_tag" || aq.Type == aquaTypeHTTP || aq.Type == aquaTypeGitHubContent || aq.Type == aquaTypeGitHubArchive)
}

// forgeOffers lists a repository's releases.
func (v *versionResolver) forgeOffers(ctx context.Context, rr releaseRef, aq *AquaPackage, newest string, allowPre bool, cutoff time.Time) ([]offer, error) {
	var out []offer
	add := func(rels []forgeapi.Release) (enough bool) {
		for i := range rels {
			if r := &rels[i]; r.TagName == newest || offered(r, newest, aq, allowPre) {
				at := releasedAt(r, rr.Host)
				out = append(out, offer{version: r.TagName, out: at})
				enough = enough || !at.IsZero() && !at.After(cutoff)
			}
		}
		return enough
	}
	f := v.forges.github
	var err error
	if rr.Host == releaseHostGitLab {
		f = v.forges.gitlab
		var rels []forgeapi.Release
		rels, err = f.releases(ctx, rr.Path)
		add(rels)
	} else {
		err = f.newestReleases(ctx, rr.Path, olderReleasePages, add)
	}
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(out, func(o offer) bool { return o.version == newest }) {
		// Older than what was read, or a tag without a release.
		if rel, _, terr := f.releaseByTag(ctx, rr.Path, newest); terr == nil {
			add([]forgeapi.Release{rel})
		}
	}
	return out, nil
}

// offered reports whether an update may take r while newest waits.
func offered(r *forgeapi.Release, newest string, aq *AquaPackage, allowPre bool) bool {
	prefix, filter := "", ""
	if aq != nil {
		prefix, filter = aq.VersionPrefix, aq.VersionFilter
	}
	if r.Prerelease || isPrereleaseTag(r.TagName, prefix) {
		return allowPre && takesPrerelease(r, newest, aq)
	}
	return !r.Draft && r.TagName != "" && tagPasses(r.TagName, prefix, filter)
}

// releasedAt is when r came out. GitLab lets a maker write released_at, so the
// later of it and created_at counts there.
func releasedAt(r *forgeapi.Release, host string) time.Time {
	if host == releaseHostGitLab && r.CreatedAt.After(r.PublishedAt) {
		return r.CreatedAt
	}
	return r.PublishedAt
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
	status, installed := st.Tools[name]
	seen := offer{version: status.SeenVersion, out: status.SeenAt}
	d, err := e.versions.Choose(ctx, t, e.aquaDef(t.Source), age, seen)
	if err != nil || !installed || d.seen == seen {
		return d, err
	}
	return d, e.store.MutateState(func(s *State) {
		if row, ok := s.Tools[name]; ok {
			row.SeenVersion, row.SeenAt = d.seen.version, d.seen.out
			s.Tools[name] = row
		}
	})
}

// tell writes what waits into a job's output.
func (d *decision) tell(name string, output func(string)) {
	if d.waiting != "" {
		output(fmt.Sprintf("%s: %s waits until %s", name, d.waiting, clock(d.until)))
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
		e.log.Warn("toolbelt: installing a version although its source does not say since when it is out", "tool", name, "version", d.take)
	}
	return d.take, nil
}

// dependencyCutoff is the moment after which nothing that t brings along may
// have been published, zero for no limit: the wait's, or the day of t's own
// version where that is later, since nothing older may exist that it works with.
func (e *Engine) dependencyCutoff(ctx context.Context, t *Tool) (time.Time, error) {
	m, err := e.store.LoadManifest()
	if err != nil || m.MinReleaseAgeDays == 0 {
		return time.Time{}, err
	}
	offers, err := e.versions.offers(ctx, t.Source, true, nil, t.Version, time.Time{})
	if err != nil {
		return time.Time{}, fmt.Errorf("since when %s is out: %w", t.Version, err)
	}
	cutoff := time.Now().Add(-m.releaseAge())
	i := slices.IndexFunc(offers, func(o offer) bool { return o.version == t.Version })
	if i < 0 || offers[i].out.IsZero() {
		return time.Time{}, weburl.Fixed("the registry does not say since when "+t.Version+" is out", ErrUpstream)
	}
	if own := offers[i].out.Add(time.Minute); own.After(cutoff) {
		cutoff = own
	}
	return cutoff.UTC().Truncate(time.Second), nil
}

// Settings are the choices in tools.json that hold for every tool.
type Settings struct {
	// MinReleaseAgeDays is Manifest.MinReleaseAgeDays.
	MinReleaseAgeDays int `json:"min_release_age_days"`
}

// Settings reads the choices that hold for every tool.
func (e *Engine) Settings() (Settings, error) {
	m, err := e.store.LoadManifest()
	if err != nil {
		return Settings{}, err
	}
	return Settings{MinReleaseAgeDays: m.MinReleaseAgeDays}, nil
}

// SetSettings writes s to tools.json. It takes effect at the next update and
// starts no job.
func (e *Engine) SetSettings(s Settings) error {
	done, err := e.admit()
	if err != nil {
		return err
	}
	defer done()
	if bad := validateReleaseAge(s.MinReleaseAgeDays); bad != nil {
		return bad
	}
	err = e.store.MutateManifest(func(m *Manifest) error {
		m.MinReleaseAgeDays = s.MinReleaseAgeDays
		return nil
	})
	if err == nil {
		e.versions.forgetWaits()
	}
	return err
}

// forgetWaits drops what waits: the next update decides by the new setting.
func (v *versionResolver) forgetWaits() {
	v.mu.Lock()
	defer v.mu.Unlock()
	for key, d := range v.cache {
		if d.waiting != "" {
			delete(v.cache, key)
		}
	}
}
