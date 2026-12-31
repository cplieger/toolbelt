package toolbelt

import (
	"log/slog"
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
	job, err := e.Add(t.Context(), &AddRequest{Name: "x", Source: "npm:x", Version: version, Pin: pin, AllowScripts: true})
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

// TestUpdate_AHeldToolThatIsPinned pins that a pin keeps the row where it is
// until the user updates it by its name, and that the version offered is the one
// such an update goes to.
func TestUpdate_AHeldToolThatIsPinned(t *testing.T) {
	e, argv := heldEngine(t, "7.1.2", true)
	before := len(readArgv(t, argv))
	for _, step := range []struct {
		names         []string
		want, offered string
		calls         int
	}{{nil, "7.1.2", "1.0.0", 0}, {[]string{"x"}, "1.0.0", "", 1}} {
		job, err := e.Update(step.names...)
		if err != nil {
			t.Fatal(err)
		}
		waitJob(t, e, job.ID)
		if got := rowOf(t, e); got.Version != step.want || got.Latest != step.offered || !got.Pin || len(readArgv(t, argv))-before != step.calls {
			t.Errorf("Update(%q): version %s, latest %q, pin %v, %d npm calls; want %s, %q and %d", step.names, got.Version, got.Latest, got.Pin, len(readArgv(t, argv))-before, step.want, step.offered, step.calls)
		}
	}
}

// TestInventory_AHeldRowSaysWhatTheAppSays pins that the reason for the hold,
// which an app adds later, reaches a row that was there before.
func TestInventory_AHeldRowSaysWhatTheAppSays(t *testing.T) {
	e, _ := heldEngine(t, "7.1.2", false)
	e.catalog.Store(&Catalog{Entries: map[string]CatalogEntry{"x": {Name: "x", Source: "npm:x", Version: "1.0.0", Description: "Held at 1: y needs it."}}})
	if got := rowOf(t, e); got.Description != "Held at 1: y needs it." {
		t.Errorf("description = %q, want the app's", got.Description)
	}
}

// TestInstall_ARowWithoutAVersionTakesTheHeldOne pins a hand-written row: it
// never passes through the newest version first.
func TestInstall_ARowWithoutAVersionTakesTheHeldOne(t *testing.T) {
	e, argv := heldEngine(t, "7.1.2", false)
	if err := e.store.MutateManifest(func(m *Manifest) error {
		m.Tools["x"] = Tool{Source: "npm:x", AllowScripts: true}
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

func TestEnable_KeepsAPinnedVersion(t *testing.T) {
	yes, no := true, false
	e, _ := heldEngine(t, "7.1.2", true)
	for _, disabled := range []*bool{&yes, &no} {
		job, err := e.Patch("x", PatchRequest{Disabled: disabled})
		if err != nil {
			t.Fatal(err)
		}
		waitJob(t, e, job.ID)
	}
	if got := rowOf(t, e); got.Version != "7.1.2" {
		t.Errorf("version = %s after off and on, want the pinned 7.1.2", got.Version)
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
		"pinned at one":              {"x", Tool{Source: "npm:x", Pin: true, Version: "7.1.2"}, "1.0.0"},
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

// TestCatalogOverlays_AHeldVersionItsSourceDoesNotHave pins that a published
// list that moved a tool to another source costs the hold and not the file.
func TestCatalogOverlays_AHeldVersionItsSourceDoesNotHave(t *testing.T) {
	dir := t.TempDir()
	overlay := filepath.Join(dir, "overlay.json")
	doc := `{"entries":{"old-marker":{"version":"@scope/x@1.0.0"},"mine":{"source":"npm:mine","essential":true}}}`
	if err := os.WriteFile(overlay, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	list := bigCatalog("old-marker", "gen-old")
	marker := list.Entries["old-marker"]
	marker.Source, marker.Aqua = "npm:moved", nil
	list.Entries["old-marker"] = marker
	logs := &logCapture{}
	e, err := New(&Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(logs),
		CatalogPath: writeBaked(t, dir, list), CatalogOverlays: []string{overlay},
	})
	if err != nil {
		t.Fatal(err)
	}
	shutdownForTest(t, e)
	mine, _ := e.cat().Lookup("mine")
	if moved, _ := e.cat().Lookup("old-marker"); moved.Version != "" || !mine.Essential || !logs.has("WARN", "tools.overlay.version_ignored", "tool=old-marker") {
		t.Errorf("version %q, mine essential %v, logs %q; want no hold, the rest of the file and a line on it", moved.Version, mine.Essential, logs.all())
	}
}

// TestApplyOverlay_HoldsAPublishedTool pins the short form: a patch with the
// version alone, judged by the rules of the entry's own source.
func TestApplyOverlay_HoldsAPublishedTool(t *testing.T) {
	c := &Catalog{Entries: map[string]CatalogEntry{"x": {Name: "x", Source: "npm:x"}}}
	if err := ApplyOverlay(c, []byte(`{"entries":{"x":{"version":"6.0.3"}}}`), nil); err != nil || c.Entries["x"].Version != "6.0.3" {
		t.Errorf("ApplyOverlay = %v, version %q; want 6.0.3", err, c.Entries["x"].Version)
	}
	for name, doc := range map[string]string{
		"a patch":  `{"entries":{"x":{"version":"^6"}}}`,
		"an entry": `{"entries":{"y":{"source":"npm:y","version":"^6"}}}`,
	} {
		if err := ApplyOverlay(c, []byte(doc), nil); err == nil || !strings.Contains(err.Error(), ".version") {
			t.Errorf("%s with a range = %v, want the version refused", name, err)
		}
	}
}
