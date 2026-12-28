package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/cplieger/toolbelt/v3"
)

// checksumRule says where a publisher puts the SHA-256 of an artifact whose
// aqua definition names no checksum. A rule makes the checksum compulsory, so
// it covers only versions that were found to have one.
type checksumRule struct {
	// at is how the addresses that have a checksum begin. Another address of the
	// definition, one a later version of it brings too, gets none.
	at []string
	// of is the checksum's address template, made from the artifact's.
	of func(artifact string) string
	// since is the first version with a checksum, for a definition that uses
	// one address for all of them; empty means every version has one.
	since string
	// format is the checksum file's aqua file_format, empty for a list.
	format string
}

// digestAlone is the file_format of a file that holds the digest and no name.
const digestAlone = "raw"

func besideArtifact(artifact string) string { return artifact + ".sha256" }

// inFolder names a file beside the artifact.
func inFolder(file string) func(string) string {
	return func(artifact string) string { return artifact[:strings.LastIndex(artifact, "/")+1] + file }
}

// checksumRules is keyed by aqua ref. Each was looked up on 27 December 2026
// over several versions; a definition that gains a checksum of its own wins.
var checksumRules = map[string]checksumRule{
	"nodejs/node": {
		at: []string{"https://nodejs.org/dist/", "https://unofficial-builds.nodejs.org/download/release/"},
		of: inFolder("SHASUMS256.txt"),
	},
	// golang.org/dl redirects archives alone. Go up to 1.6 has no checksum and is
	// refused.
	"golang/go": {at: []string{"https://golang.org/dl/"}, format: digestAlone, of: func(artifact string) string {
		return strings.Replace(artifact, "https://golang.org/dl/", "https://dl.google.com/go/", 1) + ".sha256"
	}},
	"docker/cli":            {at: []string{"https://download.docker.com/{{.OS}}/static/stable/"}, of: besideArtifact, since: "29.10.0"},
	"blender/blender":       {at: []string{"https://download.blender.org/release/"}, of: inFolder("blender-{{trimV .Version}}.sha256")},
	"getdbt.com/dbt-fusion": {at: []string{"https://public.cdn.getdbt.com/fs/cli/"}, of: besideArtifact},
	"crossplane/cli":        {at: []string{"https://cli.crossplane.io/"}, of: besideArtifact, format: digestAlone},
	// The older versions, without a checksum, have no processor in the address.
	"SonarSource/sonar-scanner-cli": {
		at: []string{"https://binaries.sonarsource.com/Distribution/sonar-scanner-cli/sonar-scanner-cli-{{.SemVer}}-{{.OS}}-{{.Arch}}."},
		of: besideArtifact, format: digestAlone,
	},
	// The older ones, without a checksum, end in .exe on every system.
	"SonarSource/sonarqube-cli": {
		at: []string{"https://binaries.sonarsource.com/Distribution/sonarqube-cli/{{.Version}}/{{.OS}}/sonarqube-cli-{{.Version}}-{{.OS}}-{{.Arch}}.bin"},
		of: besideArtifact, format: digestAlone,
	},
}

// covers reports whether the artifacts at url have a checksum.
func (r *checksumRule) covers(url string) bool {
	return slices.ContainsFunc(r.at, func(start string) bool { return strings.HasPrefix(url, start) })
}

// checksum is the checksum of the artifact at url: nil without an address of
// its own, and off for one the rule does not cover, so that it takes none over
// from the definition around it.
func (r *checksumRule) checksum(url string) *toolbelt.AquaChecksum {
	switch {
	case url == "":
		return nil
	case !r.covers(url):
		return &toolbelt.AquaChecksum{Enabled: new(false)}
	}
	return &toolbelt.AquaChecksum{Type: aquaTypeHTTP, URL: r.of(url), Algorithm: "sha256", FileFormat: r.format}
}

// addChecksum gives p the rule for ref, unless p names a checksum anywhere. It
// reports false for a rule that fits no address of p any more.
func addChecksum(ref string, p *toolbelt.AquaPackage) (fits bool) {
	rule, ok := checksumRules[ref]
	if !ok || namesChecksum(p) {
		return true
	}
	if rule.since != "" {
		return rule.splitRanges(p)
	}
	p.Checksum = rule.checksum(p.URL)
	fits = rule.covers(p.URL)
	fits = rule.addToOverrides(p.Overrides) || fits
	for i := range p.VersionOverrides {
		vo := &p.VersionOverrides[i]
		if vo.URL != nil {
			vo.Checksum = rule.checksum(*vo.URL)
			fits = fits || rule.covers(*vo.URL)
		}
		fits = rule.addToOverrides(vo.Overrides) || fits
	}
	return fits
}

// splitRanges puts in front of each version range of p whose address the rule
// covers a copy of it for the versions from r.since on, which has the checksum.
// The root becomes the first range.
func (r *checksumRule) splitRanges(p *toolbelt.AquaPackage) (fits bool) {
	ranges := append([]toolbelt.AquaVersionOverride{{VersionConstr: p.VersionConstr}}, p.VersionOverrides...)
	p.VersionConstr, p.VersionOverrides = "false", nil
	for _, vo := range ranges {
		url := p.URL
		if vo.URL != nil {
			url = *vo.URL
		}
		if r.covers(url) {
			fits = true
			from := vo
			from.Checksum = r.checksum(url)
			// A range without overrides of its own has the root's.
			if from.Overrides == nil {
				from.Overrides = p.Overrides
			}
			from.Overrides = slices.Clone(from.Overrides)
			r.addToOverrides(from.Overrides)
			from.VersionConstr = fmt.Sprintf("semver(%q)", ">= "+r.since)
			if vo.VersionConstr != "" {
				from.VersionConstr = "(" + vo.VersionConstr + ") and " + from.VersionConstr
			}
			p.VersionOverrides = append(p.VersionOverrides, from)
		}
		p.VersionOverrides = append(p.VersionOverrides, vo)
	}
	return fits
}

func (r *checksumRule) addToOverrides(overrides []toolbelt.AquaOverride) (fits bool) {
	for i := range overrides {
		o := &overrides[i]
		o.Checksum = r.checksum(o.URL)
		fits = fits || r.covers(o.URL)
	}
	return fits
}

func namesChecksum(p *toolbelt.AquaPackage) bool {
	named := p.Checksum != nil
	overrides := p.Overrides
	for i := range p.VersionOverrides {
		named = named || p.VersionOverrides[i].Checksum != nil
		overrides = append(slices.Clip(overrides), p.VersionOverrides[i].Overrides...)
	}
	for i := range overrides {
		named = named || overrides[i].Checksum != nil
	}
	return named
}
