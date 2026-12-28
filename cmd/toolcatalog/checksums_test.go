package main

import (
	"cmp"
	"strings"
	"testing"

	"github.com/cplieger/toolbelt/v3"
)

// TestReadAquaDef_AddsAPublishersChecksum pins where each kind of rule applies:
// to the artifact's own address, from the version that first has a checksum,
// and never over one the definition names.
func TestReadAquaDef_AddsAPublishersChecksum(t *testing.T) {
	const docker = `packages:
  - type: http
    repo_owner: docker
    repo_name: cli
    url: https://download.docker.com/{{.OS}}/static/stable/{{.Arch}}/docker-{{trimV .Version}}.tgz
    format: tgz
    version_constraint: semver(">= 23.0.0")
    files: [{name: docker, src: docker/docker}]
    version_overrides:
      - version_constraint: semver("< 23.0.0")
        files: [{name: docker, src: docker/docker}, {name: dockerd, src: docker/dockerd}]
`
	const dockerLater = `packages:
  - type: http
    repo_owner: docker
    repo_name: cli
    url: https://download.docker.com/{{.OS}}/static/stable/{{.Arch}}/docker-{{trimV .Version}}.tgz
    format: tgz
    version_constraint: semver(">= 31.0.0")
    files: [{name: docker, src: docker/docker}, {name: new, src: docker/new}]
    version_overrides:
      - version_constraint: semver(">= 30.0.0")
        url: https://elsewhere.example.com/docker-{{trimV .Version}}.tgz
        files: [{name: docker, src: docker/docker}]
      - version_constraint: "true"
        files: [{name: docker, src: docker/docker}]
`
	const node = `packages:
  - type: http
    repo_owner: nodejs
    repo_name: node
    version_constraint: "false"
    version_overrides:
      - version_constraint: "true"
        url: https://nodejs.org/dist/{{.Version}}/node-{{.Version}}-{{.OS}}.{{.Format}}
        format: tar.gz
        files: [{name: node}]
        overrides:
          - goos: linux
            goarch: arm64
            url: https://unofficial-builds.nodejs.org/download/release/{{.Version}}/node-{{.Version}}-musl.tar.gz
`
	const crossplane = `packages:
  - type: http
    repo_owner: crossplane
    repo_name: cli
    version_constraint: "false"
    format: raw
    files: [{name: crossplane}]
    version_overrides:
      - version_constraint: semver("< 2.3.0")
        url: https://releases.crossplane.io/{{.Version}}/crank
      - version_constraint: semver("< 3.0.0")
        url: https://cli.crossplane.io/{{.Version}}/crossplane
      - version_constraint: "true"
        url: https://get.example.com/{{.Version}}/crossplane
`
	const blender = `packages:
  - type: http
    repo_owner: blender
    repo_name: blender
    version_constraint: "false"
    version_overrides:
      - version_constraint: "true"
        url: https://download.blender.org/release/Blender{{(semver .Version).Major}}.{{(semver .Version).Minor}}/blender-{{trimV .Version}}-{{.OS}}-x64.{{.Format}}
        format: tar.xz
        files: [{name: blender}]
`
	const dbt = `packages:
  - type: http
    repo_owner: ryan-pip
    repo_name: dbt-fusion-versions
    url: https://public.cdn.getdbt.com/fs/cli/fs-{{.Version}}-{{.Arch}}-{{.OS}}.{{.Format}}
    format: tar.gz
    replacements: {linux: unknown-linux-gnu, amd64: x86_64}
    files: [{name: dbt}]
`
	const scanner = `packages:
  - type: http
    repo_owner: SonarSource
    repo_name: sonar-scanner-cli
    files: [{name: sonar-scanner}]
    format: zip
    version_constraint: "false"
    version_overrides:
      - version_constraint: semver("< 6.1.0")
        url: https://binaries.sonarsource.com/Distribution/sonar-scanner-cli/sonar-scanner-cli-{{.SemVer}}-{{.OS}}.{{.Format}}
      - version_constraint: "true"
        url: https://binaries.sonarsource.com/Distribution/sonar-scanner-cli/sonar-scanner-cli-{{.SemVer}}-{{.OS}}-{{.Arch}}.{{.Format}}
        replacements: {amd64: x64}
`
	const sonar = `packages:
  - type: http
    repo_owner: SonarSource
    repo_name: sonarqube-cli
    files: [{name: sonar}]
    format: raw
    version_constraint: "false"
    version_overrides:
      - version_constraint: semver("< 0.14.0.2224")
        url: https://binaries.sonarsource.com/Distribution/sonarqube-cli/{{.Version}}/{{.OS}}/sonarqube-cli-{{.Version}}-{{.OS}}-{{.Arch}}.exe
      - version_constraint: "true"
        url: https://binaries.sonarsource.com/Distribution/sonarqube-cli/{{.Version}}/{{.OS}}/sonarqube-cli-{{.Version}}-{{.OS}}-{{.Arch}}.bin
`
	const golang = `packages:
  - type: http
    repo_owner: golang
    repo_name: go
    url: https://golang.org/dl/{{.Version}}.{{.OS}}-{{.Arch}}.{{.Format}}
    format: tar.gz
    files: [{name: go, src: go/bin/go}]
`
	const moved = golang + `    version_constraint: semver("< 2.0.0")
    version_overrides:
      - version_constraint: "true"
        url: https://get.example.com/{{.Version}}.tar.gz
`
	for name, tc := range map[string]struct {
		ref, def, version, want, format string
		alg                             string // sha256 for none
		files                           int    // 0 is not looked at
	}{
		"beside the artifact":               {ref: "docker/cli", def: docker, version: "v29.10.0", want: "https://download.docker.com/linux/static/stable/amd64/docker-29.10.0.tgz.sha256"},
		"a version before the first one":    {ref: "docker/cli", def: docker, version: "v29.9.1"},
		"an old range of the definition":    {ref: "docker/cli", def: docker, version: "v20.10.24"},
		"a later range of the definition":   {ref: "docker/cli", def: dockerLater, version: "v31.0.0", files: 2, want: "https://download.docker.com/linux/static/stable/amd64/docker-31.0.0.tgz.sha256"},
		"a range at another address":        {ref: "docker/cli", def: dockerLater, version: "v30.1.0", files: 1},
		"its range before, from the first":  {ref: "docker/cli", def: dockerLater, version: "v29.10.0", files: 1, want: "https://download.docker.com/linux/static/stable/amd64/docker-29.10.0.tgz.sha256"},
		"its range before, too early":       {ref: "docker/cli", def: dockerLater, version: "v29.9.1", files: 1},
		"a list in the artifact's folder":   {ref: "nodejs/node", def: node, version: "v26.0.0", want: "https://nodejs.org/dist/v26.0.0/SHASUMS256.txt"},
		"the range that has them":           {ref: "crossplane/cli", def: crossplane, version: "v2.3.0", want: "https://cli.crossplane.io/v2.3.0/crossplane.sha256", format: "raw"},
		"a range without one":               {ref: "crossplane/cli", def: crossplane, version: "v1.20.0"},
		"a later range at another address":  {ref: "crossplane/cli", def: crossplane, version: "v3.0.0"},
		"the same behind a root that has":   {ref: "golang/go", def: moved, version: "2.0.0"},
		"Blender":                           {ref: "blender/blender", def: blender, version: "v5.0.1", want: "https://download.blender.org/release/Blender5.0/blender-5.0.1.sha256"},
		"dbt Fusion":                        {ref: "getdbt.com/dbt-fusion", def: dbt, version: "v2.0.1", want: "https://public.cdn.getdbt.com/fs/cli/fs-v2.0.1-x86_64-unknown-linux-gnu.tar.gz.sha256"},
		"SonarScanner":                      {ref: "SonarSource/sonar-scanner-cli", def: scanner, version: "8.0.1.6346", want: "https://binaries.sonarsource.com/Distribution/sonar-scanner-cli/sonar-scanner-cli-8.0.1.6346-linux-x64.zip.sha256", format: "raw"},
		"an old SonarScanner":               {ref: "SonarSource/sonar-scanner-cli", def: scanner, version: "5.0.1.3006"},
		"the SonarQube CLI":                 {ref: "SonarSource/sonarqube-cli", def: sonar, version: "0.14.0.2224", want: "https://binaries.sonarsource.com/Distribution/sonarqube-cli/0.14.0.2224/linux/sonarqube-cli-0.14.0.2224-linux-amd64.bin.sha256", format: "raw"},
		"an old SonarQube CLI":              {ref: "SonarSource/sonarqube-cli", def: sonar, version: "0.13.0.2000"},
		"another host than the artifact's":  {ref: "golang/go", def: golang, version: "go1.27.5", want: "https://dl.google.com/go/go1.27.5.linux-amd64.tar.gz.sha256", format: "raw"},
		"a tool without a rule":             {ref: "o/r", def: golang, version: "go1.27.5"},
		"a definition that names one wins":  {ref: "golang/go", def: golang + "    checksum: {type: http, url: 'https://example.com/{{.Asset}}.sum', algorithm: sha512}\n", version: "go1.27.5", alg: "sha512", want: "https://example.com/go1.27.5.linux-amd64.tar.gz.sum"},
		"a definition that names it deeper": {ref: "docker/cli", def: docker + "        checksum: {type: http, url: 'https://example.com/sum', algorithm: sha512}\n", version: "v29.10.0"},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := loadAquaDef(writeAquaDef(t, tc.ref, tc.def), tc.ref)
			if err != nil {
				t.Fatal(err)
			}
			spec, err := p.ResolveSpec(tc.version)
			if err != nil {
				t.Fatal(err)
			}
			if spec.ChecksumURL != tc.want || spec.ChecksumFileFormat != tc.format || spec.ChecksumDeclared != (tc.want != "") {
				t.Errorf("checksum %q as %q, want %q as %q", spec.ChecksumURL, spec.ChecksumFileFormat, tc.want, tc.format)
			}
			if tc.want != "" && spec.ChecksumAlg != cmp.Or(tc.alg, "sha256") {
				t.Errorf("algorithm %s, want %s", spec.ChecksumAlg, cmp.Or(tc.alg, "sha256"))
			}
			if tc.files != 0 && len(spec.Files) != tc.files {
				t.Errorf("files = %+v, want %d", spec.Files, tc.files)
			}
		})
	}
}

// Each address of a definition gets the checksum of its own folder, another
// processor's too, inside a version range as well as outside one.
func TestAddChecksum_FollowsAPlatformsOwnAddress(t *testing.T) {
	const own = `
        url: https://nodejs.org/dist/{{.Version}}/node.tar.gz
        overrides:
          - goarch: arm64
            url: https://unofficial-builds.nodejs.org/download/release/{{.Version}}/node-musl.tar.gz
          - goarch: riscv64
            url: https://example.com/{{.Version}}/node.tar.gz
`
	p, err := loadAquaDef(writeAquaDef(t, "nodejs/node", `packages:
  - type: http
    repo_owner: nodejs
    repo_name: node
    files: [{name: node}]
    version_constraint: semver(">= 20.0.0")`+strings.ReplaceAll(own, "\n    ", "\n")+`    version_overrides:
      - version_constraint: "true"`+own), "nodejs/node")
	if err != nil {
		t.Fatal(err)
	}
	for where, overrides := range map[string][]toolbelt.AquaOverride{"the root": p.Overrides, "a range": p.VersionOverrides[0].Overrides} {
		if got, want := overrides[0].Checksum, "https://unofficial-builds.nodejs.org/download/release/{{.Version}}/SHASUMS256.txt"; got == nil || got.URL != want {
			t.Errorf("%s: checksum = %+v, want %s", where, got, want)
		}
		if got := overrides[1].Checksum; got == nil || got.Enabled == nil || *got.Enabled {
			t.Errorf("%s: checksum of an address without a rule = %+v, want it off", where, got)
		}
	}
}

// A platform's own address inside a range that is split gets no checksum of the
// range's, and the older versions keep theirs as it was.
func TestAddChecksum_ASplitRangeLeavesAnotherPlatformsAddress(t *testing.T) {
	p, err := loadAquaDef(writeAquaDef(t, "docker/cli", `packages:
  - type: http
    repo_owner: docker
    repo_name: cli
    url: https://download.docker.com/{{.OS}}/static/stable/{{.Arch}}/docker.tgz
    files: [{name: docker}]
    overrides:
      - goarch: riscv64
        url: https://elsewhere.example.com/docker.tgz
`), "docker/cli")
	if err != nil {
		t.Fatal(err)
	}
	if got := p.VersionOverrides[0].Overrides[0].Checksum; got == nil || got.Enabled == nil || *got.Enabled {
		t.Errorf("checksum of the other address = %+v, want it off", got)
	}
	if got := p.Overrides[0].Checksum; got != nil {
		t.Errorf("checksum of the older versions = %+v, want none", got)
	}
}

// A definition whose addresses all moved loses its checksums, which the compiler
// says instead of staying silent.
func TestReadAquaDef_WarnsOfARuleThatFitsNothing(t *testing.T) {
	var out strings.Builder
	old := stderr
	stderr = &out
	t.Cleanup(func() { stderr = old })
	for ref, want := range map[string]bool{"docker/cli": true, "nodejs/node": true, "o/r": false} {
		out.Reset()
		if _, err := readAquaDef(writeAquaDef(t, ref, `packages: [{type: http, repo_owner: o, repo_name: r, url: "https://example.com/{{.Version}}", files: [{name: x}]}]`), ref); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(out.String(), "the checksum rule for "+ref+" fits no address"); got != want {
			t.Errorf("%s: warned %q, want a warning: %v", ref, out.String(), want)
		}
	}
}
