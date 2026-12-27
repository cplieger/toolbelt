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
	// of is the checksum's address template, made from the artifact's.
	of func(artifact string) string
	// since is the first version with a checksum, for a definition that uses
	// one address for all of them; empty means every version has one.
	since string
	// format is the checksum file's aqua file_format, empty for a list.
	format string
	// newest limits the rule to the last version range, which has the address
	// that carries checksums.
	newest bool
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
	"nodejs/node": {of: inFolder("SHASUMS256.txt")},
	// golang.org/dl redirects archives alone.
	"golang/go": {format: digestAlone, of: func(artifact string) string {
		return strings.Replace(artifact, "https://golang.org/dl/", "https://dl.google.com/go/", 1) + ".sha256"
	}},
	"docker/cli":                    {of: besideArtifact, since: "29.10.0"},
	"blender/blender":               {of: inFolder("blender-{{trimV .Version}}.sha256")},
	"getdbt.com/dbt-fusion":         {of: besideArtifact},
	"crossplane/cli":                {of: besideArtifact, format: digestAlone, newest: true},
	"SonarSource/sonar-scanner-cli": {of: besideArtifact, format: digestAlone, newest: true},
	"SonarSource/sonarqube-cli":     {of: besideArtifact, format: digestAlone, newest: true},
}

// addChecksum gives p the rule for ref, unless p names a checksum anywhere.
func addChecksum(ref string, p *toolbelt.AquaPackage) {
	rule, ok := checksumRules[ref]
	if !ok || namesChecksum(p) {
		return
	}
	at := func(url string) *toolbelt.AquaChecksum {
		if url == "" {
			return nil
		}
		return &toolbelt.AquaChecksum{Type: aquaTypeHTTP, URL: rule.of(url), Algorithm: "sha256", FileFormat: rule.format}
	}
	if rule.since != "" {
		// The root becomes a range of its own behind the one with checksums.
		p.VersionOverrides = append([]toolbelt.AquaVersionOverride{
			{VersionConstr: fmt.Sprintf("semver(%q)", ">= "+rule.since), Checksum: at(p.URL)},
			{VersionConstr: p.VersionConstr},
		}, p.VersionOverrides...)
		p.VersionConstr = "false"
		return
	}
	if !rule.newest {
		p.Checksum = at(p.URL)
		addToOverrides(p.Overrides, at)
	}
	for i := range p.VersionOverrides {
		vo := &p.VersionOverrides[i]
		if rule.newest && i < len(p.VersionOverrides)-1 {
			continue
		}
		if vo.URL != nil {
			vo.Checksum = at(*vo.URL)
		}
		addToOverrides(vo.Overrides, at)
	}
}

func addToOverrides(overrides []toolbelt.AquaOverride, at func(string) *toolbelt.AquaChecksum) {
	for i := range overrides {
		if sum := at(overrides[i].URL); sum != nil {
			overrides[i].Checksum = sum
		}
	}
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
