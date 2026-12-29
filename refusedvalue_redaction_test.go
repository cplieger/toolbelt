package toolbelt

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/core/pathinside"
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
	removable := func(st *ToolStatus) error {
		_, err := in.removableBins("tool", SourceAqua, st)
		return err
	}
	httpRoot := &AquaPackage{Type: aquaTypeHTTP, URL: "https://h.invalid/a.zip"}
	badVersion := func() error {
		_, err := httpRoot.resolveSpecFor("1.0 "+m, goarchAMD64)
		return err
	}
	waited := func() error {
		_, err := newTestEngine(t, &Catalog{}).Wait(t.Context(), m)
		return err
	}
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"package type": {resolve(&AquaPackage{Type: m}), "aqua: type is not supported"},
		"aqua version": {
			badVersion(),
			"aqua: version is not a release tag, which allows only letters, digits, '.', '-', '_', '+', '@' and '/' between segments",
		},
		"verified goarch":      {httpRoot.Verify(goarchAMD64, m), "aqua: goarches[1] is not amd64 or arm64"},
		"unknown job":          {waited(), "toolbelt: unknown job"},
		"claimed bin name":     {claimLongName(t), "declared file files[0] could not be linked: look up the bin/ entry: file name too long"},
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
		"recorded bin":        {removable(&ToolStatus{Bins: []string{"ok", m + "/x"}}), "recorded bins[1] of tool is not named by one path component"},
		"recorded pm bin":     {removable(&ToolStatus{Bins: []string{"ok"}, PMBins: []string{"ok2", m + "/x"}}), "recorded pm_bins[1] of tool is not named by one path component"},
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
	want := "skipping tool: declared file files[0] was not found: no file of that name was extracted, and the artifact holds 0 executables rather than one"
	if len(output) != 1 || output[0] != want {
		t.Errorf("job output = %q, want [%q]", output, want)
	}
}

// claimLongName installs an archive whose declared bin name the filesystem
// cannot look up in bin/, so the claim's lookup fails with a path error.
func claimLongName(t *testing.T) error {
	t.Helper()
	base := t.TempDir()
	artifact := filepath.Join(base, "download.tar.gz")
	f, err := os.Create(artifact)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "tool", Mode: 0o755, Size: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("#!\n")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []io.Closer{tw, gz, f} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	in := &installer{toolsDir: filepath.Join(base, "tools"), output: func(string) {}}
	if err := os.MkdirAll(in.binDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	spec := &InstallSpec{Format: formatTarGz, Files: []AquaFile{{Name: strings.Repeat("n", 300), Src: "tool"}}}
	_, _, err = in.extractAndSwap(t.Context(), "tool", "1.0.0", spec, openArtifact(t, artifact))
	if !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Errorf("extractAndSwap = %v, want the lookup's ENAMETOOLONG kept for errors.Is", err)
	}
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		t.Errorf("errors.As reaches the lookup's *fs.PathError in %v", err)
	}
	return err
}
