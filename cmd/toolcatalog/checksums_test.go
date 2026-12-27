package main

import (
	"testing"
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
      - version_constraint: "true"
        url: https://cli.crossplane.io/{{.Version}}/crossplane
`
	const golang = `packages:
  - type: http
    repo_owner: golang
    repo_name: go
    url: https://golang.org/dl/{{.Version}}.{{.OS}}-{{.Arch}}.{{.Format}}
    format: tar.gz
    files: [{name: go, src: go/bin/go}]
`
	for name, tc := range map[string]struct{ ref, def, version, want, format string }{
		"beside the artifact":               {ref: "docker/cli", def: docker, version: "v29.10.0", want: "https://download.docker.com/linux/static/stable/amd64/docker-29.10.0.tgz.sha256"},
		"a version before the first one":    {ref: "docker/cli", def: docker, version: "v29.9.1"},
		"an old range of the definition":    {ref: "docker/cli", def: docker, version: "v20.10.24"},
		"a list in the artifact's folder":   {ref: "nodejs/node", def: node, version: "v26.0.0", want: "https://nodejs.org/dist/v26.0.0/SHASUMS256.txt"},
		"the newest range alone":            {ref: "crossplane/cli", def: crossplane, version: "v2.3.0", want: "https://cli.crossplane.io/v2.3.0/crossplane.sha256", format: "raw"},
		"a range without one":               {ref: "crossplane/cli", def: crossplane, version: "v1.20.0"},
		"another host than the artifact's":  {ref: "golang/go", def: golang, version: "go1.27.5", want: "https://dl.google.com/go/go1.27.5.linux-amd64.tar.gz.sha256", format: "raw"},
		"a tool without a rule":             {ref: "o/r", def: golang, version: "go1.27.5"},
		"a definition that names one wins":  {ref: "golang/go", def: golang + "    checksum: {type: http, url: 'https://example.com/{{.Asset}}.sum', algorithm: sha512}\n", version: "go1.27.5", want: "https://example.com/go1.27.5.linux-amd64.tar.gz.sum"},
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
		})
	}
}

// Each address of a definition gets the checksum of its own folder, another
// processor's too.
func TestAddChecksum_FollowsAPlatformsOwnAddress(t *testing.T) {
	p, err := loadAquaDef(writeAquaDef(t, "nodejs/node", `packages:
  - type: http
    repo_owner: nodejs
    repo_name: node
    url: https://nodejs.org/dist/{{.Version}}/node.tar.gz
    files: [{name: node}]
    overrides:
      - goos: linux
        goarch: arm64
        url: https://unofficial-builds.nodejs.org/download/release/{{.Version}}/node-musl.tar.gz
`), "nodejs/node")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := p.Overrides[0].Checksum, "https://unofficial-builds.nodejs.org/download/release/{{.Version}}/SHASUMS256.txt"; got == nil || got.URL != want {
		t.Errorf("checksum = %+v, want %s", got, want)
	}
}
