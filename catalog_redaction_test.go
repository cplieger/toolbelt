package toolbelt

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cplieger/go/pathinside"
)

// lockedBuffer is a bytes.Buffer the job worker's logger and the test can
// share.
type lockedBuffer struct {
	buf bytes.Buffer
	mu  sync.Mutex
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// hasControl reports a decoded control byte: a raw ESC or newline, or the
// JSON escape slog's JSON handler writes for one.
func hasControl(s string) bool {
	return strings.ContainsAny(s, "\x1b\n\r") || strings.Contains(s, `\u001b`) || strings.Contains(s, `\n`)
}

// TestAquaTemplateErrorsOmitTheTemplate: a URL template can carry a
// credential, and Go's template parser and executor quote the template's
// text, so a failure names the field (and the override index) only.
func TestAquaTemplateErrorsOmitTheTemplate(t *testing.T) {
	const marker = "sigMARKER"
	parseFail := "https://h/x?sig=" + marker + "{{"
	execFail := "https://h/x?sig=" + marker + `{{index "` + marker + `" 99}}`
	funcFail := "https://h/{{" + marker + "fn}}"
	cases := map[string]struct {
		pkg   AquaPackage
		field string
	}{
		"parse":        {AquaPackage{Type: aquaTypeHTTP, URL: parseFail}, "url template does not parse"},
		"execute":      {AquaPackage{Type: aquaTypeHTTP, URL: execFail}, "url template failed to execute"},
		"unknown func": {AquaPackage{Type: aquaTypeHTTP, URL: funcFail}, "url template does not parse"},
		"asset":        {AquaPackage{Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "r", Asset: parseFail}, "asset template does not parse"},
		"file src":     {AquaPackage{Type: aquaTypeHTTP, URL: "https://h/a.zip", Files: []AquaFile{{Name: "a", Src: execFail}}}, "files[].src template failed to execute"},
		"checksum url": {AquaPackage{Type: aquaTypeHTTP, URL: "https://h/a.zip", Checksum: &AquaChecksum{Type: aquaTypeHTTP, Algorithm: "sha256", URL: parseFail}}, "checksum.url template does not parse"},
		"override url": {AquaPackage{
			Type: aquaTypeHTTP, URL: "https://h/a.zip", VersionConstr: `Version startsWith "2."`,
			VersionOverrides: []AquaVersionOverride{{VersionConstr: `Version startsWith "1."`, URL: new(execFail)}},
		}, "version_overrides[0].url template failed to execute"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := tc.pkg.resolveSpecFor("1.0.0", goarchAMD64)
			if err == nil {
				t.Fatal("resolveSpecFor accepted a broken template")
			}
			if strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), tc.field) {
				t.Errorf("error = %q, want the field %q and no template text", err, tc.field)
			}
		})
	}

	checks := map[string]struct {
		pkg   AquaPackage
		field string
	}{
		"url":          {AquaPackage{URL: parseFail}, "url template does not parse"},
		"unknown func": {AquaPackage{URL: funcFail}, "url template does not parse"},
		"override":     {AquaPackage{VersionOverrides: []AquaVersionOverride{{}, {URL: new(funcFail)}}}, "version_overrides[1].url template does not parse"},
		"override checksum": {AquaPackage{VersionOverrides: []AquaVersionOverride{{
			Checksum: &AquaChecksum{Type: aquaTypeHTTP, URL: parseFail},
		}}}, "version_overrides[0].checksum.url template does not parse"},
	}
	for name, tc := range checks {
		t.Run("CheckTemplates "+name, func(t *testing.T) {
			err := tc.pkg.CheckTemplates()
			if err == nil || strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), tc.field) {
				t.Errorf("CheckTemplates = %v, want the field %q and no template text", err, tc.field)
			}
		})
	}
}

// TestCatalogTextIsSanitizedInErrors: owner, repo, version, types, formats,
// file names and reasons are published catalog text, kept but passed through
// textsafe so they cannot put a terminal escape into a log or stderr.
func TestCatalogTextIsSanitizedInErrors(t *testing.T) {
	const esc = "x\x1b[31mMARKER\nline"
	errs := map[string]error{}
	_, errs["no asset"] = (&AquaPackage{RepoOwner: esc, RepoName: "r", NoAsset: true}).resolveSpecFor(esc, goarchAMD64)
	_, errs["unsupported env"] = (&AquaPackage{RepoOwner: "o", RepoName: esc, SupportedEnvs: []string{"darwin"}}).resolveSpecFor("1", goarchAMD64)
	_, errs["package type"] = (&AquaPackage{Type: esc}).resolveSpecFor("1", goarchAMD64)
	_, errs["checksum type"] = (&AquaPackage{Type: aquaTypeHTTP, URL: "https://h/a.zip", Checksum: &AquaChecksum{Type: esc, Algorithm: "sha256"}}).resolveSpecFor("1", goarchAMD64)
	_, errs["no override"] = (&AquaPackage{VersionConstr: `Version startsWith "9."`}).flatten(esc)
	_, errs["absolute src"] = safeJoin(pathinside.Root(t.TempDir()), "/abs"+esc)
	_, errs["escaping src"] = safeJoin(pathinside.Root(t.TempDir()), "../"+esc)
	errs["format"] = extractArtifact(t.Context(), io.NewSectionReader(strings.NewReader(""), 0, 0), esc, t.TempDir(), "b")
	_, errs["file name"] = (&installer{toolsDir: t.TempDir()}).stageArtifact(t.Context(), "n", "1",
		&InstallSpec{Files: []AquaFile{{Name: "a/" + esc}}}, nil, t.TempDir())

	cat := &Catalog{
		Entries:     map[string]CatalogEntry{},
		Unavailable: map[string]CatalogEntry{"widget": {Name: "widget", Reason: esc}},
	}
	for i, err := range VerifyCatalog(cat, []string{"widget"}) {
		errs["verify "+string(rune('0'+i))] = err
	}
	e := newTestEngine(t, cat)
	_, errs["add"] = e.Add(t.Context(), &AddRequest{Name: "widget"})

	for name, err := range errs {
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		if hasControl(err.Error()) || !strings.Contains(err.Error(), "MARKER") {
			t.Errorf("%s: error = %q, want the catalog text kept without a control byte", name, err)
		}
	}
}

// TestCatalogRefreshSanitizesRefsAndGenerated: refs and the generated stamp
// are fetched text. Job output cleans refs; generated is shown only when it
// parses as RFC 3339, in the job output and in the log.
func TestCatalogRefreshSanitizesRefsAndGenerated(t *testing.T) {
	const genMarker = "9999-GENMARKER\x1b[31m"
	fresh := bigCatalog("new-marker", genMarker)
	fresh.Refs = map[string]string{"mi\x1bse": "v\x1b[31mREFMARKER"}
	fresh.Commits = map[string]string{"mi\x1bse": "c0ffee"}
	body := catalogJSON(t, fresh)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	t.Cleanup(srv.Close)

	logs := &lockedBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	dir := t.TempDir()
	cfg := &Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: logger,
		CatalogPath: writeBaked(t, dir, bigCatalog("old-marker", "0")),
		Refresh:     &CatalogRefresh{URL: srv.URL},
	}
	e := newRefreshEngine(t, cfg)
	var output []string
	for range 2 { // the second refresh takes the already-current path
		final := refreshAndWait(t, e)
		if final.State != JobDone {
			t.Fatalf("job = %s (%s)", final.State, final.Error)
		}
		output = append(output, final.OutputTail...)
	}

	// Boot from the cache (neither stamp parses: the cache wins and logs refs),
	// then with a baked catalog whose stamp parses (logs both stamps).
	for _, bakedGen := range []string{"0", "2030-01-01T00:00:00Z"} {
		bootDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(bootDir, cachedCatalogName), body, 0o600); err != nil {
			t.Fatal(err)
		}
		newRefreshEngine(t, &Config{
			ConfigDir: bootDir, ToolsDir: filepath.Join(bootDir, "tools"), Logger: logger,
			CatalogPath: writeBaked(t, bootDir, bigCatalog("old-marker", bakedGen)),
			Refresh:     &CatalogRefresh{URL: srv.URL},
		})
	}

	all := strings.Join(output, "\n") + logs.String()
	if strings.Contains(all, "GENMARKER") {
		t.Errorf("output or log carries the unparseable generated stamp:\n%s", all)
	}
	for _, l := range output {
		if hasControl(l) {
			t.Errorf("job output line %q carries a control byte", l)
		}
	}
	if !strings.Contains(all, "REFMARKER") || !strings.Contains(logs.String(), "catalog loaded from refresh cache") ||
		!strings.Contains(logs.String(), "baked catalog newer") {
		t.Errorf("want the sanitized refs kept and both boot lines logged:\n%s", all)
	}
}

// TestBootSelectionComparesInstants pins that the boot catalog is chosen by
// the instant each stamp names, and that a stamp which does not parse never
// wins over one that does.
func TestBootSelectionComparesInstants(t *testing.T) {
	cases := map[string]struct {
		baked, cached string
		want          bool
	}{
		"later baked wins":               {"2026-01-02T00:00:00Z", "2026-01-01T00:00:00Z", true},
		"offset names an earlier time":   {"2026-01-01T10:00:00+05:00", "2026-01-01T06:00:00Z", false},
		"unparseable baked loses":        {"zzzz", "2026-01-01T00:00:00Z", false},
		"parsed baked beats unparseable": {"2026-01-01T00:00:00Z", "zzzz", true},
		"equal stamps keep the cache":    {"2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := bakedIsNewer(tc.baked, tc.cached); got != tc.want {
				t.Errorf("bakedIsNewer(%q, %q) = %t, want %t", tc.baked, tc.cached, got, tc.want)
			}
		})
	}
}
