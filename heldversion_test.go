package toolbelt

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// heldEngine is an engine whose catalog holds the npm tool x at 1.0.0 and whose
// manifest has it at version, installed.
func heldEngine(t *testing.T, version string, pin bool) (e *Engine, argv string) {
	t.Helper()
	argv = fakeNpm(t)
	e = newTestEngine(t, &Catalog{
		Entries:  map[string]CatalogEntry{"x": {Name: "x", Source: "npm:x", Version: "1.0.0"}},
		Backends: map[string]string{SourceNpm: ""},
	})
	job, err := e.Add(t.Context(), &AddRequest{Name: "x", Source: "npm:x", Version: version, Pin: pin})
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, job.ID); final.State != JobDone {
		t.Fatalf("install = %s %s", final.State, final.Error)
	}
	return e, argv
}

func rowOf(t *testing.T, e *Engine) ToolInfo {
	t.Helper()
	inv, err := e.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	return inv.Tools[0]
}

// TestUpdate_GoesToTheHeldVersion pins what a held version is for: a tool that
// ran ahead of what another one needs comes back at the next update, without a
// question to its registry, and the inventory offers no other version.
func TestUpdate_GoesToTheHeldVersion(t *testing.T) {
	e, argv := heldEngine(t, "7.1.2", false)
	if got := rowOf(t, e); got.Latest != "1.0.0" {
		t.Errorf("latest = %q, want the held 1.0.0", got.Latest)
	}
	job, err := e.Update()
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, job.ID); final.State != JobDone {
		t.Fatalf("update = %s %s", final.State, final.Error)
	}
	got := rowOf(t, e)
	if calls := readArgv(t, argv); got.Version != "1.0.0" || got.InstalledVersion != "1.0.0" || got.Latest != "" || !strings.HasSuffix(calls[len(calls)-1], " x@1.0.0") {
		t.Errorf("row = %s installed %s latest %q after npm %q, want 1.0.0 and nothing newer", got.Version, got.InstalledVersion, got.Latest, calls)
	}
}

// TestUpdate_APinWinsOverAHeldVersion pins that a row the user pinned is not
// held: no update of all moves it, one by its name asks the registry as it
// always did, and the inventory offers the held version nowhere.
func TestUpdate_APinWinsOverAHeldVersion(t *testing.T) {
	e, argv := heldEngine(t, "7.1.2", true)
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"version":"7.2.0"}`) }))
	e.versions = newTestVersionResolver(srv.Client())
	before := len(readArgv(t, argv))
	for _, step := range []struct {
		names []string
		want  string
		calls int
	}{{nil, "7.1.2", 0}, {[]string{"x"}, "7.2.0", 1}} {
		job, err := e.Update(step.names...)
		if err != nil {
			t.Fatal(err)
		}
		waitJob(t, e, job.ID)
		if got := rowOf(t, e); got.Version != step.want || got.Latest == "1.0.0" || len(readArgv(t, argv))-before != step.calls {
			t.Errorf("Update(%q): version %s, latest %q, %d npm calls; want %s and %d", step.names, got.Version, got.Latest, len(readArgv(t, argv))-before, step.want, step.calls)
		}
	}
}

// TestInstall_ARowWithoutAVersionTakesTheHeldOne pins a hand-written row: it
// never passes through the newest version first.
func TestInstall_ARowWithoutAVersionTakesTheHeldOne(t *testing.T) {
	e, argv := heldEngine(t, "7.1.2", false)
	if err := e.store.MutateManifest(func(m *Manifest) error {
		m.Tools["x"] = Tool{Source: "npm:x"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	job, err := e.Install("x")
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, e, job.ID)
	if calls := readArgv(t, argv); rowOf(t, e).Version != "1.0.0" || !strings.HasSuffix(calls[len(calls)-1], " x@1.0.0") {
		t.Errorf("version %s after npm %q, want the held 1.0.0", rowOf(t, e).Version, calls)
	}
}

// TestEnable_StartsAtTheHeldVersion pins a tool that was switched off while it
// ran ahead: no update is offered meanwhile, and both ways of switching it on
// go to the held version at once.
func TestEnable_StartsAtTheHeldVersion(t *testing.T) {
	yes, no := true, false
	for name, enable := range map[string]func(e *Engine) (*Job, error){
		"by the user": func(e *Engine) (*Job, error) { return e.Patch("x", PatchRequest{Disabled: &no}) },
		"by a tool that needs it": func(e *Engine) (*Job, error) {
			return e.Add(t.Context(), &AddRequest{Name: "y", Source: SourceManual, Version: "1", Install: binStub("y"), Requires: []string{"x"}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := heldEngine(t, "7.1.2", false)
			job, err := e.Patch("x", PatchRequest{Disabled: &yes})
			if err != nil {
				t.Fatal(err)
			}
			waitJob(t, e, job.ID)
			if got := rowOf(t, e); got.Latest != "" {
				t.Errorf("latest of a disabled row = %q, want none", got.Latest)
			}
			if job, err = enable(e); err != nil {
				t.Fatal(err)
			}
			if final := waitJob(t, e, job.ID); final.State != JobDone {
				t.Fatalf("job = %s %s", final.State, final.Error)
			}
			if got := rowOf(t, e); got.Version != "1.0.0" || !got.Installed {
				t.Errorf("row = %s installed %v, want the held 1.0.0", got.Version, got.Installed)
			}
		})
	}
}

func TestHeldVersion_IsForTheEntrysOwnRowAlone(t *testing.T) {
	c := &Catalog{Entries: map[string]CatalogEntry{
		"x": {Name: "x", Source: "npm:x", Version: "1.0.0"},
		"a": {Name: "a", Source: "apt:a", Version: "1.0-1"},
		"m": {Name: "m", Source: SourceManual, Version: "1", Install: "true"},
	}}
	for name, tc := range map[string]struct {
		row  string
		tool Tool
		want string
	}{
		"its row":                    {"x", Tool{Source: "npm:x", Version: "7.1.2"}, "1.0.0"},
		"pinned without a version":   {"x", Tool{Source: "npm:x", Pin: true}, "1.0.0"},
		"pinned at one":              {"x", Tool{Source: "npm:x", Pin: true, Version: "7.1.2"}, ""},
		"disabled":                   {"x", Tool{Source: "npm:x", Disabled: true}, ""},
		"the user's own from a fork": {"x", Tool{Source: "npm:@fork/x"}, ""},
		"apt":                        {"a", Tool{Source: "apt:a"}, ""},
		"manual":                     {"m", Tool{Source: SourceManual}, ""},
		"not in the catalog":         {"z", Tool{Source: "npm:z"}, ""},
	} {
		if got := c.heldVersion(tc.row, &tc.tool); got != tc.want {
			t.Errorf("%s: held at %q, want %q", name, got, tc.want)
		}
	}
}

// fakeNpm puts an npm on PATH that notes its arguments and installs x.
func fakeNpm(t *testing.T) (argv string) {
	t.Helper()
	dir := t.TempDir()
	argv = filepath.Join(dir, "argv")
	script := "#!/bin/sh\necho \"$*\" >> " + argv + "\n" +
		"printf '#!/bin/sh\\necho x\\n' > \"$NPM_CONFIG_PREFIX/bin/x\"; chmod +x \"$NPM_CONFIG_PREFIX/bin/x\"\n"
	if err := os.WriteFile(filepath.Join(dir, "npm"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argv
}
