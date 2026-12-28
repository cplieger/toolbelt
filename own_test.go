package toolbelt

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// ownSource serves the app's own tool at each version of files, until it is
// closed for the test.
type ownSource struct {
	files  map[string]string
	client *http.Client
	down   bool
}

func newOwnSource(t *testing.T, files map[string]string) *ownSource {
	t.Helper()
	s := &ownSource{files: files}
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		file, ok := s.files[filepath.Base(filepath.Dir(r.URL.Path))]
		if !ok || s.down {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, file)
	}))
	s.client = srv.Client()
	return s
}

func sha256Of(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (s *ownSource) entry(version string) CatalogEntry {
	return CatalogEntry{
		Description: "the app's engine", Source: "aqua:app/kiro", Version: version, VersionArgs: []string{"--version"},
		Digests: map[string]string{runtime.GOARCH: sha256Of(s.files[version])},
		Aqua:    &AquaPackage{Type: aquaTypeHTTP, RepoOwner: "app", RepoName: "kiro", URL: "https://dl.example.com/{{.Version}}/kiro-{{.Arch}}", Format: formatRaw, Files: []AquaFile{{Name: "kiro"}}},
	}
}

// engine is an engine whose app fixes kiro at version, over dir when there is
// one already.
func (s *ownSource) engine(t *testing.T, version string, over *Engine) *Engine {
	t.Helper()
	own, err := ownTools(map[string]CatalogEntry{"kiro": s.entry(version)})
	if err != nil {
		t.Fatal(err)
	}
	e := newTestEngineClient(t, nil, s.client, nil)
	if over != nil {
		e.store, e.toolsDir, e.inst.toolsDir = newStore(over.configDir, nil, slog.Default()), over.toolsDir, over.toolsDir
	}
	e.own, e.store.own = own, own
	e.catalog.Store(&Catalog{Entries: map[string]CatalogEntry{"kiro": own["kiro"]}})
	return e
}

func kiro(version string) string { return "#!/bin/sh\necho kiro " + version + "\n" }

func wantInstalled(t *testing.T, e *Engine, version string) Installed {
	t.Helper()
	got, ok, err := e.Installed(t.Context(), "kiro")
	if err != nil || !ok || got.Version != version || !strings.HasSuffix(got.Path, filepath.Join("opt", "kiro", version, "kiro")) {
		t.Fatalf("Installed = %+v, %v, %v; want %s from its own folder", got, ok, err, version)
	}
	return got
}

// TestOwn_StandsApartFromTheList pins what an own tool is for: installed at the
// app's version, listed, in no file, and changed by nobody.
func TestOwn_StandsApartFromTheList(t *testing.T) {
	e := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")}).engine(t, "1.0.0", nil)
	seedManifest(t, e, map[string]Tool{"other": manualEntry("other")})
	if _, ok, err := e.Installed(t.Context(), "kiro"); ok || err != nil {
		t.Errorf("Installed before = %v, %v; want none", ok, err)
	}
	if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Fatal(err)
	}
	wantInstalled(t, e, "1.0.0")

	inv, err := e.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(inv.Tools, func(row ToolInfo) bool { return row.Name == "kiro" })
	if i < 0 || !inv.Tools[i].Own || !inv.Tools[i].Installed || inv.Tools[i].Checksum != checksumVerified || inv.Tools[i].Latest != "" {
		t.Errorf("Inventory = %+v, want the row of the app's own tool", inv.Tools)
	}
	off, version := true, "2.0.0"
	if _, err := e.Patch("kiro", PatchRequest{Disabled: &off, Version: &version}); !errors.Is(err, ErrEssential) {
		t.Errorf("Patch = %v, want ErrEssential", err)
	}
	if _, _, err := e.Remove("kiro"); !errors.Is(err, ErrEssential) {
		t.Errorf("Remove = %v, want ErrEssential", err)
	}
	if _, err := e.Add(t.Context(), &AddRequest{Name: "kiro", Source: "npm:kiro", Version: "9.0.0"}); !errors.Is(err, ErrExists) {
		t.Errorf("Add = %v, want ErrExists", err)
	}
	reconcile(t, e)
	update(t, e)
	wantInstalled(t, e, "1.0.0")
	if data, err := os.ReadFile(e.store.manifestPath); err != nil || strings.Contains(string(data), "kiro") {
		t.Errorf("tools.json = %s, %v; want no word of it", data, err)
	}
}

// A row of the same name that a person or an older app wrote does not count.
func TestOwn_IgnoresARowOfItsName(t *testing.T) {
	e := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")}).engine(t, "1.0.0", nil)
	e.store.own = nil
	seedManifest(t, e, map[string]Tool{"kiro": {Source: "npm:kiro", Version: "9.0.0", Disabled: true}})
	e.store.own = e.own
	if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Fatal(err)
	}
	reconcile(t, e)
	wantInstalled(t, e, "1.0.0")
}

func TestOwn_InstallsWhileTheListIsBroken(t *testing.T) {
	e := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")}).engine(t, "1.0.0", nil)
	broken := []byte(`{"version":2,"tools":{`)
	if err := os.WriteFile(e.store.manifestPath, broken, 0o600); err != nil {
		t.Fatal(err)
	}
	e.store = newStore(e.configDir, nil, slog.Default())
	if err := e.store.initFiles(); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("Setup: %v, want a list that is broken from the start", err)
	}
	if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Fatal(err)
	}
	wantInstalled(t, e, "1.0.0")
	if data, err := os.ReadFile(e.store.manifestPath); err != nil || string(data) != string(broken) {
		t.Errorf("tools.json = %s, %v; want the person's bytes", data, err)
	}
}

// TestOwn_ANewVersionThatCannotBeHad pins what stays in use for each reason a new
// version does not come, and that the right one comes as soon as it can.
func TestOwn_ANewVersionThatCannotBeHad(t *testing.T) {
	for name, tc := range map[string]struct {
		file   string
		digest string
		want   string
	}{
		"it is not there":           {want: "HTTP 404"},
		"it is another file":        {file: kiro("2.0.0"), digest: sha256Of("another"), want: "another SHA-256 than the app fixed"},
		"it does not start":         {file: "#!/bin/sh\nexit 127\n", want: "failed its install check"},
		"it says another version":   {file: kiro("3.0.0"), want: "failed its install check"},
		"it is no digest it states": {file: kiro("2.0.0"), digest: strings.ToUpper(sha256Of(kiro("2.0.1"))[7:]), want: "digest"},
	} {
		t.Run(name, func(t *testing.T) {
			src := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")})
			first := src.engine(t, "1.0.0", nil)
			if err := first.EnsureInstalled(t.Context(), "kiro"); err != nil {
				t.Fatal(err)
			}
			if tc.file != "" {
				src.files["2.0.0"] = tc.file
			}
			entry := src.entry("2.0.0")
			if tc.digest != "" {
				entry.Digests = map[string]string{runtime.GOARCH: tc.digest}
			}
			own, err := ownTools(map[string]CatalogEntry{"kiro": entry})
			if err != nil {
				if !strings.Contains(err.Error(), tc.want) {
					t.Errorf("ownTools = %v, want %q", err, tc.want)
				}
				return
			}
			second := src.engine(t, "1.0.0", first)
			second.own = own
			if err := second.EnsureInstalled(t.Context(), "kiro"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("EnsureInstalled = %v, want %q", err, tc.want)
			}
			wantInstalled(t, second, "1.0.0")
		})
	}
}

// TestFallBack_AKeptVersionComesBack pins the last way out: the version in use is
// broken on disk and cannot be had again, so the one kept from before serves
// until it can.
func TestFallBack_AKeptVersionComesBack(t *testing.T) {
	src := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0"), "2.0.0": kiro("2.0.0")})
	first := src.engine(t, "1.0.0", nil)
	if err := first.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Fatal(err)
	}
	second := src.engine(t, "2.0.0", first)
	if err := second.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Fatal(err)
	}
	got := wantInstalled(t, second, "2.0.0")
	if err := os.WriteFile(got.Path, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	src.down = true
	if err := second.EnsureInstalled(t.Context(), "kiro"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("EnsureInstalled = %v, want what kept 2.0.0 away", err)
	}
	wantInstalled(t, second, "1.0.0")
	src.down = false
	if err := second.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Errorf("EnsureInstalled once it can be had = %v", err)
	}
	wantInstalled(t, second, "2.0.0")
}

// The same for a tool of the list, whose row goes on asking for its version.
func TestFallBack_KeepsAskingForTheRowsVersion(t *testing.T) {
	files := map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1", "v2.0.0": "#!/bin/sh\necho tool 2"}
	client, cat := releaseFixture(t, files)
	e := newTestEngineClient(t, cat, client, nil)
	addFixtureTool(t, e, "tool", "v1.0.0", false)
	if final := update(t, e); final.State != JobDone {
		t.Fatalf("update = %s %s", final.State, final.Error)
	}
	path, err := filepath.EvalSymlinks(filepath.Join(e.binDir(), "tool"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	two := files["v2.0.0"]
	delete(files, "v2.0.0")
	if final := reconcile(t, e); final.State != JobFailed {
		t.Errorf("the repair = %s, want it failed", final.State)
	}
	if row := rowOf(t, e); row.Version != "v2.0.0" || row.InstalledVersion != "v1.0.0" || !row.Installed || row.LastError == "" || runTool(e, "tool") != "tool 1" {
		t.Errorf("row %s, installed %s (%v), last_error %q, answers %q; want v1.0.0 in use and v2.0.0 asked for", row.Version, row.InstalledVersion, row.Installed, row.LastError, runTool(e, "tool"))
	}
	files["v2.0.0"] = two
	if final := reconcile(t, e); final.State != JobDone || runTool(e, "tool") != "tool 2" {
		t.Errorf("the next pass = %s %q, tool answers %q; want v2.0.0 back", final.State, final.Error, runTool(e, "tool"))
	}
}

// The app may run the version it was started with, so an update keeps its folder
// whatever Config.KeepVersions says.
func TestOwn_TheVersionBeforeStaysOnDisk(t *testing.T) {
	src := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0"), "2.0.0": kiro("2.0.0")})
	first := src.engine(t, "1.0.0", nil)
	if err := first.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Fatal(err)
	}
	running := wantInstalled(t, first, "1.0.0").Path
	second := src.engine(t, "2.0.0", first)
	second.keepVersions = -1
	if err := second.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(running); err != nil {
		t.Errorf("the version the app runs: %v, want it kept", err)
	}
}

// Installed answers while another job runs.
func TestInstalled_WhileAJobRuns(t *testing.T) {
	e := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")}).engine(t, "1.0.0", nil)
	if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Fatal(err)
	}
	job, err := e.Add(t.Context(), &AddRequest{Name: "slow", Source: SourceManual, Version: "1", Install: "exec sleep 60"})
	if err != nil {
		t.Fatal(err)
	}
	until(t, "the job runs", func() bool { active, _ := e.Jobs(); return active != nil && active.State == JobRunning })
	wantInstalled(t, e, "1.0.0")
	e.CancelJob(job.ID)
	waitJob(t, e, job.ID)
}

func TestInstalled_OfATool(t *testing.T) {
	e := newTestEngineClient(t, nil, nil, nil)
	writeStub(t, e, "a", "echo a")
	seedManifest(t, e, map[string]Tool{"a": manualEntry("a"), "off": disabledEntry("off")})
	if err := e.store.setToolStatus("a", func(s *ToolStatus) { s.InstalledVersion, s.Bins = "1", []string{"a"} }); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := e.Installed(t.Context(), "a"); err != nil || !ok || got.Version != "1" || filepath.Base(got.Path) != "a" {
		t.Errorf("Installed = %+v, %v, %v; want version 1", got, ok, err)
	}
	if _, ok, err := e.Installed(t.Context(), "off"); ok || err != nil {
		t.Errorf("Installed of a disabled tool = %v, %v; want none", ok, err)
	}
	if _, _, err := e.Installed(t.Context(), "nobody"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Installed of no tool = %v, want ErrNotFound", err)
	}
}

func TestOwnTools_RefusesWhatIsNotFixed(t *testing.T) {
	src := &ownSource{files: map[string]string{"1.0.0": kiro("1.0.0")}}
	for name, tc := range map[string]struct {
		change func(*CatalogEntry)
		want   string
	}{
		"no version":               {func(ce *CatalogEntry) { ce.Version = "" }, "needs a version"},
		"no digest":                {func(ce *CatalogEntry) { ce.Digests = nil }, "needs the digest"},
		"another machine's digest": {func(ce *CatalogEntry) { ce.Digests = map[string]string{"mips": ce.Digests[runtime.GOARCH]} }, "for " + runtime.GOARCH},
		"a digest without a name":  {func(ce *CatalogEntry) { ce.Digests = map[string]string{runtime.GOARCH: strings.Repeat("a", 64)} }, "as sha256:"},
		"a short digest":           {func(ce *CatalogEntry) { ce.Digests = map[string]string{runtime.GOARCH: "sha256:abcd"} }, "64 hex digits"},
		"a source without files":   {func(ce *CatalogEntry) { ce.Source = "npm:kiro" }, "aqua: source"},
		"no definition":            {func(ce *CatalogEntry) { ce.Aqua = nil }, "the definition"},
		"a requirement":            {func(ce *CatalogEntry) { ce.Requires = []string{"node"} }, "cannot require"},
	} {
		entry := src.entry("1.0.0")
		tc.change(&entry)
		if _, err := ownTools(map[string]CatalogEntry{"kiro": entry}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	if _, err := New(&Config{ConfigDir: t.TempDir(), ToolsDir: t.TempDir(), Own: map[string]CatalogEntry{"kiro": {}}}); err == nil || !strings.Contains(err.Error(), `Own["kiro"]`) {
		t.Errorf("New = %v, want the entry named", err)
	}
}
