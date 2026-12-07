package toolbelt

import (
	"os"
	"path/filepath"
	"strings"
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
