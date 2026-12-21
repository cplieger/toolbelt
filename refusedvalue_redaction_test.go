package toolbelt

import (
	"io"
	"strings"
	"testing"

	"github.com/cplieger/go/pathinside"
)

// TestRefusedUpstreamValuesAreNamedByField: a value the catalog, a registry
// or a release supplies and the engine refuses is named by its field and
// position, never quoted, since nothing proves it holds what its field holds.
func TestRefusedUpstreamValuesAreNamedByField(t *testing.T) {
	const m = "MARKER"
	resolve := func(p *AquaPackage) error {
		_, err := p.resolveSpecFor("1.0.0", goarchAMD64)
		return err
	}
	httpPkg := func(format string, c *AquaChecksum) *AquaPackage {
		return &AquaPackage{Type: aquaTypeHTTP, URL: "https://h.invalid/a.zip", Format: format, Checksum: c}
	}
	sums := func(typ, alg, format string) *AquaChecksum {
		return &AquaChecksum{Type: typ, Algorithm: alg, URL: "https://h.invalid/sums", FileFormat: format}
	}
	chosen := func(asset string) error {
		_, err := chooseReleaseAssetNamed([]string{asset}, []string{"tool"}, goarchAMD64)
		return err
	}
	var output []string
	in := &installer{toolsDir: t.TempDir(), output: func(s string) { output = append(output, s) }}
	stage := func(name string) error {
		_, err := in.stageArtifact(t.Context(), "tool", "1", &InstallSpec{Files: []AquaFile{{Name: name}}}, nil, t.TempDir())
		return err
	}
	declared := func(spec *InstallSpec) error {
		_, err := in.resolveDeclaredFiles(t.TempDir(), spec)
		return err
	}
	joined := func(rel string) error {
		_, err := safeJoin(pathinside.Root(t.TempDir()), rel)
		return err
	}
	removable := func(bin string) error {
		_, err := in.removableBins("tool", SourceAqua, &ToolStatus{Bins: []string{"ok", bin}})
		return err
	}
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"package type":         {resolve(&AquaPackage{Type: m}), "aqua: unsupported package type"},
		"format":               {resolve(httpPkg(m, nil)), "aqua: format is not supported"},
		"checksum type":        {resolve(httpPkg("", sums(m, "sha256", ""))), "aqua: checksum.type is not supported"},
		"checksum algorithm":   {resolve(httpPkg("", sums(aquaTypeHTTP, m, ""))), "aqua: checksum.algorithm is not supported"},
		"checksum file format": {resolve(httpPkg("", sums(aquaTypeHTTP, "sha256", m))), "aqua: checksum.file_format is not supported"},
		"archive format": {
			extractArtifact(t.Context(), io.NewSectionReader(strings.NewReader(""), 0, 0), m, t.TempDir(), "b"),
			"unsupported archive format",
		},
		"verified algorithm": {in.verifyChecksum(t.Context(), downloaded{}, &InstallSpec{ChecksumAlg: m}), "checksum.algorithm is not supported"},
		"declared file name": {stage("a/" + m), "declared file files[0] is not named by one path component"},
		"absolute file path": {joined("/" + m), "absolute path not allowed"},
		"escaping file path": {joined("../" + m), "path escapes install dir"},
		"missing file path": {
			declared(&InstallSpec{Files: []AquaFile{{Name: "tool", Src: m + "/tool"}}}),
			"declared file files[0] missing after extract: no such file or directory",
		},
		"searched file path": {
			declared(&InstallSpec{Files: []AquaFile{{Name: "tool", Src: m + "/tool"}}, SearchFiles: true}),
			"the artifact contains none of the 1 declared executables",
		},
		"recorded bin":        {removable(m + "/x"), "recorded bin 1 of tool is not named by one path component"},
		"release asset shape": {chosen(m + ".json"), "no installable asset among 1 files"},
		"release asset OS":    {chosen(m + "-darwin-amd64.tar.gz"), "every installable asset of the 1 files names another OS"},
		"release asset arch":  {chosen(m + "-linux-arm64.tar.gz"), "no asset for linux/amd64 among the 1 candidates"},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.err == nil || tc.err.Error() != tc.want {
				t.Errorf("error = %v, want %q", tc.err, tc.want)
			}
		})
	}
	for _, line := range output {
		if strings.Contains(line, m) {
			t.Errorf("job output %q quotes a refused value", line)
		}
	}
}
