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

// A newer version that fails its check is refused as ever, and the row goes to
// the version that works.
func TestFallBack_ANewVersionThatDoesNotWork(t *testing.T) {
	files := map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1", "v2.0.0": "#!/bin/sh\necho tool 2"}
	e := brokenInUse(t, files)
	files["v3.0.0"] = "#!/bin/sh\nexit 127\n"
	if final := update(t, e, "tool"); final.State != JobFailed {
		t.Errorf("update = %s, want it failed", final.State)
	}
	if row := rowOf(t, e); row.Version != "v1.0.0" || row.InstalledVersion != "v1.0.0" || !strings.Contains(row.LastError, "v3.0.0 failed its install check") || runTool(e, "tool") != "tool 1" {
		t.Errorf("row %s, installed %s, last_error %q, answers %q; want v1.0.0 and the reason", row.Version, row.InstalledVersion, row.LastError, runTool(e, "tool"))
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

// The versions of another source go with the first install from the new one: none
// can stand in for it.
func TestPruneSuperseded_AnotherSource(t *testing.T) {
	for name, tc := range map[string]struct{ before, want string }{
		"the same source": {"release:github/o/r", "v1.0.0 v2.0.0"},
		"another source":  {"aqua:o/r", "v2.0.0"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEngine(t, nil)
			root := filepath.Join(e.inst.optDir(), "r")
			mkdirs(t, filepath.Join(root, "v1.0.0"))
			mkdirs(t, filepath.Join(root, "v2.0.0"))
			e.pruneSuperseded("r", &Tool{Source: "release:github/o/r", Version: "v2.0.0"}, &ToolStatus{Source: tc.before})
			dirents, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			var left []string
			for _, d := range dirents {
				left = append(left, d.Name())
			}
			if got := strings.Join(left, " "); got != tc.want {
				t.Errorf("opt/r holds %s, want %s", got, tc.want)
			}
		})
	}
}
