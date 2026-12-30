package toolbelt

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

// A tools folder may be moved: the links an engine made there lead to
// the files beside them again, and what a person linked is left alone.
func TestRelink_AfterToolsDirMoved(t *testing.T) {
	in, target := ownershipInstaller(t)
	in.log = slog.New(slog.DiscardHandler)
	other := &installer{toolsDir: t.TempDir()}
	mine := filepath.Join(other.optDir(), "tool", "1", "tool")
	if err := os.MkdirAll(filepath.Dir(mine), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mine, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, to := range map[string]string{
		"moved":   "/config/tools/opt/tool/1/tool",
		"nested":  "/opt/tools/opt/tool/1/tool",
		"gone":    "/config/tools/opt/tool/0/tool",
		"outside": "/usr/bin/true",
		"mine":    mine,
		"tree":    "/config/tools/opt",
		"beside":  "../opt/tool/1/tool",
		"here":    target,
	} {
		if err := os.Symlink(to, filepath.Join(in.binDir(), link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(in.binDir(), "file"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	in.relink()
	for link, want := range map[string]string{
		"moved": target, "nested": target, "here": target,
		"gone": "/config/tools/opt/tool/0/tool", "outside": "/usr/bin/true", "mine": mine, "tree": "/config/tools/opt", "beside": "../opt/tool/1/tool",
	} {
		if got, err := os.Readlink(filepath.Join(in.binDir(), link)); err != nil || got != want {
			t.Errorf("%s leads to %q, %v; want %q", link, got, err, want)
		}
	}
	if err := in.claimBin("moved"); err != nil {
		t.Errorf("claimBin(moved) = %v, want the engine's own link", err)
	}
	if err := in.claimBin("outside"); err == nil {
		t.Error("claimBin(outside) took a person's link")
	}
}
