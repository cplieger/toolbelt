package toolbelt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/go/jsonx/v2"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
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
	offers, err := v.offers(ctx, t.Source, t.Prereleases, aq, newest)
	if err != nil {
		return decision{}, fmt.Errorf("since when its versions are out: %w", err)
	}
	prefix := ""
	if aq != nil {
		prefix = aq.VersionPrefix
	}
	d, err := choose(newest, t.Version, prefix, offers, age, seen, time.Now())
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
func choose(newest, row, prefix string, offers []offer, age time.Duration, seen offer, now time.Time) (decision, error) {
	i := slices.IndexFunc(offers, func(o offer) bool { return o.version == newest })
	if i < 0 || offers[i].out.IsZero() {
		return chooseBySight(newest, row, prefix, age, seen, now), nil
	}
	until := offers[i].out.Add(age)
	if !now.Before(until) {
		return decision{take: newest}, nil
	}
	d := decision{take: row, waiting: newest, until: until}
	for _, o := range offers {
		old := !o.withdrawn && !o.out.IsZero() && !now.Before(o.out.Add(age))
		if old && higher(newest, o.version, prefix) && (d.take == "" || higher(o.version, d.take, prefix)) {
			d.take = o.version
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
func chooseBySight(newest, row, prefix string, age time.Duration, seen offer, now time.Time) decision {
	if row == "" {
		return decision{take: newest, undated: true}
	}
	between := higher(newest, seen.version, prefix) && higher(seen.version, row, prefix)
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

// higher reports whether a is a higher version than b. One that parses as no
// version is higher than none and lower than none.
func higher(a, b, prefix string) bool {
	av, bv := parseTagVersion(a, prefix), parseTagVersion(b, prefix)
	return av != nil && bv != nil && av.GreaterThan(bv)
}

// clock writes a moment for a person.
func clock(at time.Time) string { return at.UTC().Format("2006-01-02 15:04 UTC") }

// offers lists the versions of source that a row may take, with the time each
// came out: finished ones, or with allowPre all of them. newest is among them
// unless the source gives no time that its maker cannot write, as for a tag, a
// commit or go.dev's index.
func (v *versionResolver) offers(ctx context.Context, source string, allowPre bool, aq *AquaPackage, newest string) ([]offer, error) {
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
		all, err = v.forgeOffers(ctx, rr, nil, newest, allowPre)
	case SourceAqua:
		if ref == "nodejs/node" {
			all, err = v.nodeOffers(ctx)
		} else if owner, repo, rerr := aquaRepo(ref, aq); rerr == nil && !fromTags(ref, aq) {
			all, err = v.forgeOffers(ctx, releaseRef{Host: releaseHostGitHub, Path: owner + "/" + repo}, aq, newest, allowPre)
		}
	}
	if err != nil {
		return nil, err
	}
	prefix := ""
	if aq != nil {
		prefix = aq.VersionPrefix
	}
	return slices.DeleteFunc(all, func(o offer) bool {
		return !allowPre && o.version != newest && isPrereleaseTag(o.version, prefix)
	}), nil
}

// fromTags reports whether latestAqua reads ref's versions from a list that
// gives no time: a repository's tags, or a feed of its own.
func fromTags(ref string, aq *AquaPackage) bool {
	_, feed := runtimeVersionFeeds[ref]
	return feed || aq != nil && (aq.VersionSource == "github_tag" || aq.Type == aquaTypeHTTP || aq.Type == aquaTypeGitHubContent || aq.Type == aquaTypeGitHubArchive)
}

// forgeOffers lists a repository's releases. GitLab lets a maker write
// released_at, so the later of it and created_at counts.
func (v *versionResolver) forgeOffers(ctx context.Context, rr releaseRef, aq *AquaPackage, newest string, allowPre bool) ([]offer, error) {
	f, list := v.forges.github, v.forges.github.newestReleases
	if rr.Host == releaseHostGitLab {
		f, list = v.forges.gitlab, v.forges.gitlab.releases
	}
	rels, err := list(ctx, rr.Path)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(rels, func(r forgeapi.Release) bool { return r.TagName == newest }) {
		// Older than the 100 newest, or a tag without a release.
		if rel, _, terr := f.releaseByTag(ctx, rr.Path, newest); terr == nil {
			rels = append(rels, rel)
		}
	}
	prefix, filter := "", ""
	if aq != nil {
		prefix, filter = aq.VersionPrefix, aq.VersionFilter
	}
	var out []offer
	for i := range rels {
		r := &rels[i]
		if r.Draft || r.TagName == "" || !tagPasses(r.TagName, prefix, filter) || r.Prerelease && !allowPre && r.TagName != newest {
			continue
		}
		o := offer{version: r.TagName, out: r.PublishedAt}
		if rr.Host == releaseHostGitLab && r.CreatedAt.After(o.out) {
			o.out = r.CreatedAt
		}
		out = append(out, o)
	}
	return out, nil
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
	dec := jsonx.NewDecoder(r, 0)
	deprecated := map[string]bool{}
	times := map[string]time.Time{}
	err := dec.Object(func(key string) error {
		switch key {
		case "versions":
			return dec.Object(func(version string) error {
				var v struct {
					Deprecated any `json:"deprecated"`
				}
				if err := dec.Decode(&v); err != nil {
					return err
				}
				// The field is a text, and false or "" where a maker took it back.
				deprecated[version] = v.Deprecated != nil && v.Deprecated != false && v.Deprecated != ""
				return nil
			})
		case "time":
			return dec.Decode(&times)
		}
		return dec.Skip()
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
	offers, err := e.versions.offers(ctx, t.Source, true, nil, t.Version)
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
