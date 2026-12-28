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

// TestRemove_AFailedNpmUninstallFailsTheJob: the job fails naming the tool
// and npm's error, and the row is dropped with nothing left to retry.
func TestRemove_AFailedNpmUninstallFailsTheJob(t *testing.T) {
	const name, pkg = "pkg", "@scope/pkg"
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "npm"), []byte("#!/bin/sh\necho npm-broke >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fake+string(os.PathListSeparator)+os.Getenv("PATH"))
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{}, Backends: map[string]string{SourceNpm: ""}})
	editManifest(t, e, func(m *Manifest) { m.Tools[name] = Tool{Source: "npm:" + pkg, Version: "1.0.0"} })
	if err := e.store.setToolStatus(name, func(s *ToolStatus) { s.InstalledVersion = "1.0.0" }); err != nil {
		t.Fatal(err)
	}

	jv, _, err := e.Remove(name)
	if err != nil {
		t.Fatal(err)
	}
	final := waitJob(t, e, jv.ID)
	if final.State != JobFailed || !strings.Contains(final.Error, "npm uninstall of "+name) {
		t.Errorf("removal job = %s %q, want failed naming npm uninstall of %s", final.State, final.Error, name)
	}
	if st, ok := mustState(t, e.store).Tools[name]; ok {
		t.Errorf("state row after the failed removal = %+v, want it dropped", st)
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
		"node":     {InstalledVersion: "1", Bins: []string{"npm"}},
		"prettier": {InstalledVersion: "1.0.0"},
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

// TestRemove_UninstallsTheBackendLast: node's removal takes
// bin/npm, so the npm tool removed with it, whose name sorts after node, must
// run its uninstall first.
func TestRemove_UninstallsTheBackendLast(t *testing.T) {
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{}})
	argv := nodeWithNpm(t, e, logArgv)
	editManifest(t, e, func(m *Manifest) {
		m.Tools["node"] = Tool{Source: SourceManual, Install: "true"}
		m.Tools["prettier"] = Tool{Source: "npm:prettier", Version: "1.0.0"}
	})
	jv, _, err := e.Remove("node", "prettier")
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
	jv, err := e.Patch("node", PatchRequest{Disabled: &disabled, Force: []string{"prettier"}})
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

// TestReconcile_AnUnreadableStateStopsBeforeInstalls: the state file turns
// unreadable after Reconcile planned, so the uninstall pass refuses and no
// install runs.
func TestReconcile_AnUnreadableStateStopsBeforeInstalls(t *testing.T) {
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{}})
	editManifest(t, e, func(m *Manifest) { m.Tools["good"] = manualEntry("good") })
	if err := e.store.setToolStatus("orphan", func(s *ToolStatus) { *s = ToolStatus{InstalledVersion: "1"} }); err != nil {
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
	if final := waitJob(t, e, jv.ID); final.State != JobFailed || !strings.Contains(final.Error, "install state unreadable") {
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

// TestReconcile_AFailedDisableStillInstalls: a disabled template whose
// uninstall command fails fails the job, its row goes, and the missing entry
// still installs.
func TestReconcile_AFailedDisableStillInstalls(t *testing.T) {
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{}})
	editManifest(t, e, func(m *Manifest) {
		m.Tools["good"] = manualEntry("good")
		m.Tools["bad"] = Tool{Source: SourceManual, Install: "true", Uninstall: "exit 1", Disabled: true}
	})
	if err := e.store.setToolStatus("bad", func(s *ToolStatus) { s.InstalledVersion = "1" }); err != nil {
		t.Fatal(err)
	}

	jv, _, err := e.Reconcile(ReconcileMissing)
	if err != nil {
		t.Fatal(err)
	}
	final := waitJob(t, e, jv.ID)
	if final.State != JobFailed || !strings.Contains(final.Error, "uninstall command of bad") {
		t.Errorf("reconcile job = %s %q, want failed naming bad's uninstall command", final.State, final.Error)
	}
	st := mustState(t, e.store)
	if _, ok := st.Tools["bad"]; ok {
		t.Error("bad's row kept after its uninstall command failed, want it dropped")
	}
	if st.Tools["good"].InstalledVersion != "1" {
		t.Errorf("good after reconcile = %+v, want installed at 1", st.Tools["good"])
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

// needing is what a person who asks for name is shown: the enabled tools that need it.
func needing(t *testing.T, e *Engine, name string) []string {
	t.Helper()
	inv, err := e.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	for i := range inv.Tools {
		if inv.Tools[i].Name == name {
			return inv.Tools[i].Dependents
		}
	}
	return nil
}
