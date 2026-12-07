package toolbelt

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

// TestRemove_AFailedNpmUninstallKeepsTheRowForTheSweep: a removal whose npm
// uninstall fails keeps its state row and fails the job; the next reconcile
// finds the orphan and runs npm again from the recorded source.
func TestRemove_AFailedNpmUninstallKeepsTheRowForTheSweep(t *testing.T) {
	const pkg = "@scope/pkg"
	fake := t.TempDir()
	npm := filepath.Join(fake, "npm")
	argv := filepath.Join(fake, "argv")
	writeNpm := func(exit string) {
		script := "#!/bin/sh\necho \"$*\" >> " + argv + "\nexit " + exit + "\n"
		if err := os.WriteFile(npm, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeNpm("1")
	t.Setenv("PATH", fake+string(os.PathListSeparator)+os.Getenv("PATH"))
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{}, Backends: map[string]string{SourceNpm: ""}})
	editManifest(t, e, func(m *Manifest) { m.Tools[pkg] = Tool{Source: "npm:" + pkg, Version: "1.0.0"} })
	if err := e.store.setToolStatus(pkg, func(s *ToolStatus) {
		s.InstalledVersion = "1.0.0"
		s.Source = "npm:" + pkg
	}); err != nil {
		t.Fatal(err)
	}

	jv, _, err := e.Remove(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, jv.ID); final.State != JobFailed {
		t.Fatalf("removal job = %s, want failed (tail %v)", final.State, final.OutputTail)
	}
	if _, ok := mustState(t, e.store).Tools[pkg]; !ok {
		t.Fatal("state row dropped after a failed npm uninstall: nothing left to retry from")
	}

	writeNpm("0")
	jv, _, err = e.Reconcile(ReconcileMissing)
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, jv.ID); final.State != JobDone {
		t.Fatalf("reconcile job = %s, want done (tail %v)", final.State, final.OutputTail)
	}
	if _, ok := mustState(t, e.store).Tools[pkg]; ok {
		t.Error("state row kept after the sweep's npm uninstall succeeded")
	}
	if got := readArgv(t, argv); len(got) != 2 || !strings.HasPrefix(got[1], "uninstall -g") || !strings.HasSuffix(got[1], pkg) {
		t.Errorf("npm runs = %q, want the sweep to rerun npm uninstall %s", got, pkg)
	}
}

// nodeWithNpm installs node as a manual tool whose bin/npm runs script, with
// a PATH npm that fails, so only bin/npm can uninstall an npm tool. It records
// install state for node and prettier and returns the argv log the script can
// append to.
func nodeWithNpm(t *testing.T, e *Engine, script func(argv string) string) string {
	t.Helper()
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "npm"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fake+string(os.PathListSeparator)+os.Getenv("PATH"))
	argv := filepath.Join(fake, "argv")
	npm := filepath.Join(e.toolsDir, "opt", "node", "1", "bin", "npm")
	if err := os.MkdirAll(filepath.Dir(npm), managedDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(npm, []byte(script(argv)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.toolsDir, "bin"), managedDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(npm, filepath.Join(e.toolsDir, "bin", "npm")); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]ToolStatus{
		"node":     {InstalledVersion: "1", Source: SourceManual, Bins: []string{"npm"}},
		"prettier": {InstalledVersion: "1.0.0", Source: "npm:prettier"},
	} {
		if err := e.store.setToolStatus(name, func(st *ToolStatus) { *st = s }); err != nil {
			t.Fatal(err)
		}
	}
	return argv
}

// logArgv is a bin/npm that records each call and succeeds.
func logArgv(argv string) string { return "#!/bin/sh\necho \"$*\" >> " + argv + "\n" }

// assertBackendLast checks a job that removed node and prettier: done, no
// rows left, and bin/npm ran prettier's uninstall, which it can only do while
// node is still installed.
func assertBackendLast(t *testing.T, e *Engine, id, argv string) {
	t.Helper()
	if final := waitJob(t, e, id); final.State != JobDone {
		t.Fatalf("job = %s %q, want done", final.State, final.Error)
	}
	if left := mustState(t, e.store).Tools; len(left) != 0 {
		t.Errorf("state rows after the job = %v, want none", left)
	}
	if got := readArgv(t, argv); len(got) != 1 || !strings.HasSuffix(got[0], "prettier") {
		t.Errorf("bin/npm runs = %q, want one uninstall of prettier", got)
	}
}

// TestRemoveWithDependents_UninstallsTheBackendLast: node's removal takes
// bin/npm, so the npm tool removed with it, whose name sorts after node, must
// run its uninstall first.
func TestRemoveWithDependents_UninstallsTheBackendLast(t *testing.T) {
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{}})
	argv := nodeWithNpm(t, e, logArgv)
	editManifest(t, e, func(m *Manifest) {
		m.Tools["node"] = Tool{Source: SourceManual, Install: "true"}
		m.Tools["prettier"] = Tool{Source: "npm:prettier", Version: "1.0.0"}
	})
	jv, _, err := e.RemoveWithDependents("node")
	if err != nil {
		t.Fatal(err)
	}
	assertBackendLast(t, e, jv.ID, argv)
}

// TestPatchForceDisable_UninstallsTheBackendLast: force-disabling node
// cascades to prettier, and the disable job must uninstall prettier first.
func TestPatchForceDisable_UninstallsTheBackendLast(t *testing.T) {
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{}})
	argv := nodeWithNpm(t, e, logArgv)
	editManifest(t, e, func(m *Manifest) {
		m.Tools["node"] = Tool{Source: SourceManual, Install: "true"}
		m.Tools["prettier"] = Tool{Source: "npm:prettier", Version: "1.0.0"}
	})
	disabled := true
	jv, err := e.Patch("node", PatchRequest{Disabled: &disabled, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	assertBackendLast(t, e, jv.ID, argv)
}

// TestReconcile_SweepsAnOrphanedBackendAfterADisabledDependent: node left
// tools.json while prettier stayed as a template; one pass uninstalls the
// template's footprint before the orphaned backend.
func TestReconcile_SweepsAnOrphanedBackendAfterADisabledDependent(t *testing.T) {
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{}})
	argv := nodeWithNpm(t, e, logArgv)
	editManifest(t, e, func(m *Manifest) {
		m.Tools["prettier"] = Tool{Source: "npm:prettier", Version: "1.0.0", Disabled: true}
	})
	jv, _, err := e.Reconcile(ReconcileMissing)
	if err != nil {
		t.Fatal(err)
	}
	assertBackendLast(t, e, jv.ID, argv)
}

// TestReconcile_KeepsTheBackendOfAFailedUninstall: both rows are orphans and
// prettier's npm uninstall fails once. The first pass keeps node, so the
// second can still run npm and then remove node.
func TestReconcile_KeepsTheBackendOfAFailedUninstall(t *testing.T) {
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{}})
	argv := nodeWithNpm(t, e, func(argv string) string {
		return "#!/bin/sh\necho \"$*\" >> " + argv + "\n[ \"$(wc -l < " + argv + ")\" -gt 1 ]\n"
	})

	jv, _, err := e.Reconcile(ReconcileMissing)
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, jv.ID); final.State != JobFailed || !strings.Contains(final.Error, "kept node") {
		t.Fatalf("first reconcile = %s %q, want failed keeping node", final.State, final.Error)
	}
	st := mustState(t, e.store)
	for _, n := range []string{"node", "prettier"} {
		if _, ok := st.Tools[n]; !ok {
			t.Errorf("%s row dropped by the failed pass", n)
		}
	}
	if _, err := os.Lstat(filepath.Join(e.toolsDir, "bin", "npm")); err != nil {
		t.Errorf("bin/npm after the failed pass: %v, want it kept", err)
	}

	jv, _, err = e.Reconcile(ReconcileMissing)
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, jv.ID); final.State != JobDone {
		t.Fatalf("second reconcile = %s %q, want done", final.State, final.Error)
	}
	if left := mustState(t, e.store).Tools; len(left) != 0 {
		t.Errorf("state rows after the retry = %v, want none", left)
	}
	if got := readArgv(t, argv); len(got) != 2 || !strings.HasSuffix(got[1], "prettier") {
		t.Errorf("bin/npm runs = %q, want prettier's uninstall twice", got)
	}
}

// TestReconcile_AnUnreadableStateStopsBeforeInstalls: the state file turns
// unreadable after Reconcile planned, so the uninstall pass refuses and no
// install runs.
func TestReconcile_AnUnreadableStateStopsBeforeInstalls(t *testing.T) {
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{}})
	editManifest(t, e, func(m *Manifest) { m.Tools["good"] = manualEntry("good") })
	if err := e.store.setToolStatus("orphan", func(s *ToolStatus) { *s = ToolStatus{InstalledVersion: "1", Source: SourceManual} }); err != nil {
		t.Fatal(err)
	}
	// Reads 1 and 2 are Reconcile's admission and plan; read 3 is the pass's.
	var reads atomic.Int32
	e.store.open = func(path string) (*os.File, error) {
		if path == e.store.statePath && reads.Add(1) == 3 {
			return nil, errors.New("injected read failure")
		}
		return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	}

	jv, _, err := e.Reconcile(ReconcileMissing)
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, jv.ID); final.State != JobFailed || !strings.Contains(final.Error, ErrStateUnreadable.Error()) {
		t.Fatalf("reconcile = %s %q, want failed with ErrStateUnreadable", final.State, final.Error)
	}
	st := mustState(t, e.store)
	if _, ok := st.Tools["orphan"]; !ok {
		t.Error("orphan row dropped: the pass ran past its failed read")
	}
	if _, ok := st.Tools["good"]; ok {
		t.Errorf("good after reconcile = %+v, want no install", st.Tools["good"])
	}
}

// TestReconcile_AFailedSweepStillInstalls: an orphan whose npm uninstall
// fails keeps its row and fails the job, and the missing entry still installs.
func TestReconcile_AFailedSweepStillInstalls(t *testing.T) {
	const pkg = "@scope/pkg"
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "npm"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fake+string(os.PathListSeparator)+os.Getenv("PATH"))
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{}, Backends: map[string]string{SourceNpm: ""}})
	editManifest(t, e, func(m *Manifest) { m.Tools["good"] = manualEntry("good") })
	if err := e.store.setToolStatus(pkg, func(s *ToolStatus) {
		s.InstalledVersion = "1.0.0"
		s.Source = "npm:" + pkg
	}); err != nil {
		t.Fatal(err)
	}

	jv, _, err := e.Reconcile(ReconcileMissing)
	if err != nil {
		t.Fatal(err)
	}
	final := waitJob(t, e, jv.ID)
	if final.State != JobFailed || !strings.Contains(final.Error, pkg) {
		t.Errorf("reconcile job = %s %q, want failed naming %s", final.State, final.Error, pkg)
	}
	st := mustState(t, e.store)
	if _, ok := st.Tools[pkg]; !ok {
		t.Error("orphan row dropped after its npm uninstall failed")
	}
	if st.Tools["good"].InstalledVersion != "1" {
		t.Errorf("good after reconcile = %+v, want installed at 1", st.Tools["good"])
	}
}

// TestUninstall_AbsentVenvIsAlreadyRemoved: uv fails on a tool it does not
// have, so a retried pip removal whose venv is gone must not run it.
func TestUninstall_AbsentVenvIsAlreadyRemoved(t *testing.T) {
	argv := fakeUV(t)
	in := &installer{toolsDir: t.TempDir(), output: func(string) {}}
	if err := in.uninstall(t.Context(), "x", &Tool{Source: "pip:x"}, &ToolStatus{}); err != nil {
		t.Fatalf("uninstall = %v, want an absent venv read as removed", err)
	}
	if got := readArgv(t, argv); got != nil {
		t.Errorf("uv runs = %q, want none", got)
	}
}

// TestPublishStaged_RecoversAnOrphanedBackup: a backup with no live tree is
// the only copy a failed restore left, and the next publish must restore it
// rather than delete it. A failed rename puts the live tree back.
func TestPublishStaged_RecoversAnOrphanedBackup(t *testing.T) {
	in := &installer{toolsDir: t.TempDir(), output: func(string) {}}
	versDir := filepath.Join(in.optDir(), "tool", "1")
	backup := residue(versDir, backupSuffix)
	if err := os.MkdirAll(backup, managedDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "old"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	err := in.publishStaged("tool", "1", filepath.Join(in.optDir(), "tool", "missing-staging"), versDir)
	if err == nil {
		t.Fatal("publishStaged with no staging tree succeeded")
	}
	if _, err := os.Stat(filepath.Join(versDir, "old")); err != nil {
		t.Errorf("previous tree after the failed publish: %v, want it live again", err)
	}
	if _, err := os.Lstat(backup); !os.IsNotExist(err) {
		t.Errorf("backup after the restore: %v, want it moved back", err)
	}
}
