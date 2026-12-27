package toolbelt

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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

func TestHeldVersion_NotForAptOrManual(t *testing.T) {
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{
		"a": {Name: "a", Source: "apt:a", Version: "1.0-1"}, "m": {Name: "m", Source: SourceManual, Version: "1", Install: "true"},
	}})
	for name, source := range map[string]string{"a": "apt:a", "m": SourceManual} {
		if got := e.heldVersion(name, &Tool{Source: source}); got != "" {
			t.Errorf("%s is held at %q, want it free", source, got)
		}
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
