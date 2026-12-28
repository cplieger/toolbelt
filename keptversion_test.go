package toolbelt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// brokenInUse has tool at v1.0.0 and then v2.0.0, whose file is empty since.
func brokenInUse(t *testing.T, files map[string]string) *Engine {
	t.Helper()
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
	return e
}

// TestFallBack_KeepsAskingForTheRowsVersion pins the last way out: the version in
// use is broken on disk and cannot be had again, so the one kept from before
// serves until it can.
func TestFallBack_KeepsAskingForTheRowsVersion(t *testing.T) {
	files := map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1", "v2.0.0": "#!/bin/sh\necho tool 2"}
	e := brokenInUse(t, files)
	two := files["v2.0.0"]
	delete(files, "v2.0.0")
	if final := reconcile(t, e); final.State != JobFailed || !strings.Contains(final.Error, "v1.0.0 stays in use") {
		t.Errorf("the repair = %s %q, want it failed with what is used", final.State, final.Error)
	}
	if row := rowOf(t, e); row.Version != "v2.0.0" || row.InstalledVersion != "v1.0.0" || !row.Installed || row.LastError == "" || runTool(e, "tool") != "tool 1" {
		t.Errorf("row %s, installed %s (%v), last_error %q, answers %q; want v1.0.0 in use and v2.0.0 asked for", row.Version, row.InstalledVersion, row.Installed, row.LastError, runTool(e, "tool"))
	}
	files["v2.0.0"] = two
	if final := reconcile(t, e); final.State != JobDone || runTool(e, "tool") != "tool 2" || rowOf(t, e).LastError != "" {
		t.Errorf("the next pass = %s %q, tool answers %q; want v2.0.0 back", final.State, final.Error, runTool(e, "tool"))
	}
}

// A newer version that fails its check is refused as ever. The row goes back to
// the one before it, which is broken, and not to the one that stands in for it.
func TestFallBack_ANewVersionThatDoesNotWork(t *testing.T) {
	files := map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1", "v2.0.0": "#!/bin/sh\necho tool 2"}
	e := brokenInUse(t, files)
	files["v3.0.0"] = "#!/bin/sh\nexit 127\n"
	if final := update(t, e, "tool"); final.State != JobFailed {
		t.Errorf("update = %s, want it failed", final.State)
	}
	if row := rowOf(t, e); row.Version != "v2.0.0" || row.InstalledVersion != "v1.0.0" || row.Checksum != checksumUnverified || !strings.Contains(row.LastError, "v3.0.0 failed its install check") || !strings.Contains(row.LastError, "v1.0.0 stays in use") || runTool(e, "tool") != "tool 1" {
		t.Errorf("row %s, installed %s, checksum %q, last_error %q, answers %q; want v2.0.0 asked for, v1.0.0 in use and the reason", row.Version, row.InstalledVersion, row.Checksum, row.LastError, runTool(e, "tool"))
	}
	if final := reconcile(t, e); final.State != JobDone || runTool(e, "tool") != "tool 2" {
		t.Errorf("the next pass = %s %q, tool answers %q; want v2.0.0 back", final.State, final.Error, runTool(e, "tool"))
	}
}

// Nothing goes back while the version in use works.
func TestFallBack_LeavesAWorkingVersion(t *testing.T) {
	files := map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1", "v2.0.0": "#!/bin/sh\necho tool 2"}
	client, cat := releaseFixture(t, files)
	e := newTestEngineClient(t, cat, client, nil)
	addFixtureTool(t, e, "tool", "v1.0.0", false)
	if final := update(t, e); final.State != JobDone {
		t.Fatalf("update = %s %s", final.State, final.Error)
	}
	three := "v3.0.0"
	job, err := e.Patch("tool", PatchRequest{Version: &three})
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, job.ID); final.State != JobFailed || runTool(e, "tool") != "tool 2" || rowOf(t, e).InstalledVersion != "v2.0.0" {
		t.Errorf("a version that is not there = %s, tool answers %q; want it failed and v2.0.0 in use", final.State, runTool(e, "tool"))
	}
}

// A version that is whole on disk, whose link alone is gone, is linked again
// without a network.
func TestFallBack_TheVersionInUseIsWhole(t *testing.T) {
	files := map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1", "v2.0.0": "#!/bin/sh\necho tool 2"}
	client, cat := releaseFixture(t, files)
	e := newTestEngineClient(t, cat, client, nil)
	addFixtureTool(t, e, "tool", "v1.0.0", false)
	if final := update(t, e); final.State != JobDone {
		t.Fatalf("update = %s %s", final.State, final.Error)
	}
	clear(files)
	if err := os.Remove(filepath.Join(e.binDir(), "tool")); err != nil {
		t.Fatal(err)
	}
	if final := reconcile(t, e); final.State != JobDone || runTool(e, "tool") != "tool 2" || rowOf(t, e).InstalledVersion != "v2.0.0" || rowOf(t, e).LastError != "" {
		t.Errorf("the repair = %s %q, tool answers %q, row %+v; want v2.0.0 linked again", final.State, final.Error, runTool(e, "tool"), rowOf(t, e))
	}
}

// TestInstall_FromAnotherSource pins that a change of the source alone installs
// the tool again, also at the same version, and that no version of the old source
// is left to come back.
func TestInstall_FromAnotherSource(t *testing.T) {
	files := map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1", "v2.0.0": "#!/bin/sh\necho tool 2"}
	client, cat := releaseFixture(t, files)
	e := newTestEngineClient(t, cat, client, nil)
	addFixtureTool(t, e, "tool", "v1.0.0", false)
	if final := update(t, e); final.State != JobDone {
		t.Fatalf("update = %s %s", final.State, final.Error)
	}
	if err := e.store.MutateManifest(func(m *Manifest) error {
		row := m.Tools["tool"]
		row.Source, row.Install = SourceManual, "printf '#!/bin/sh\\necho mine\\n' > \"$OPT/x\"; chmod +x \"$OPT/x\"; ln -sf \"$OPT/x\" \"$BIN/tool\""
		m.Tools["tool"] = row
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if final := reconcile(t, e); final.State != JobDone || runTool(e, "tool") != "mine" {
		t.Errorf("the pass after the change = %s %q, tool answers %q; want the new source's", final.State, final.Error, runTool(e, "tool"))
	}
	if err := e.store.MutateManifest(func(m *Manifest) error {
		row := m.Tools["tool"]
		row.Source, row.Install = "aqua:o/tool", ""
		m.Tools["tool"] = row
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if final := reconcile(t, e); final.State != JobDone || runTool(e, "tool") != "tool 2" {
		t.Errorf("the way back = %s %q, tool answers %q; want v2.0.0", final.State, final.Error, runTool(e, "tool"))
	}
	if got := e.inst.keptVersions("tool"); len(got) != 1 || got[0] != "v2.0.0" {
		t.Errorf("opt/tool holds %q, want nothing from before the change", got)
	}
}

// A person who names the tool gets the version the row asks for tried again, and is
// not told that all is up to date.
func TestUpdate_ByNameOfARowStillToInstall(t *testing.T) {
	files := map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1", "v2.0.0": "#!/bin/sh\necho tool 2"}
	e := brokenInUse(t, files)
	two := files["v2.0.0"]
	files["v2.0.0"] = "#!/bin/sh\nexit 127\n"
	if final := reconcile(t, e); final.State != JobFailed || rowOf(t, e).InstalledVersion != "v1.0.0" || rowOf(t, e).Version != "v2.0.0" {
		t.Fatalf("the repair = %s, row %+v; want v1.0.0 in use and v2.0.0 asked for", final.State, rowOf(t, e))
	}
	files["v2.0.0"] = two
	if final := update(t, e, "tool"); final.State != JobDone || runTool(e, "tool") != "tool 2" {
		t.Errorf("update by name = %s %q, tool answers %q; want v2.0.0", final.State, final.OutputTail, runTool(e, "tool"))
	}
}

// A tool whose probe is another tool's command says nothing about its own folder.
func TestFallBack_LeavesAToolAnotherOneAnswersFor(t *testing.T) {
	files := map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1", "v2.0.0": "#!/bin/sh\necho tool 2"}
	client, cat := releaseFixture(t, files)
	entry := cat.Entries["tool"]
	entry.Probe = "other"
	cat.Entries["tool"] = entry
	e := newTestEngineClient(t, cat, client, nil)
	writeStub(t, e, "other", "echo other")
	addFixtureTool(t, e, "tool", "v1.0.0", false)
	if final := update(t, e); final.State != JobDone {
		t.Fatalf("update = %s %s", final.State, final.Error)
	}
	clear(files)
	writeStub(t, e, "other", "exit 127")
	if final := reconcile(t, e); final.State != JobFailed || runTool(e, "tool") != "tool 2" {
		t.Errorf("the repair = %s, tool answers %q; want it failed and v2.0.0 left in place", final.State, runTool(e, "tool"))
	}
}
