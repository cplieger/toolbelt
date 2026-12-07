package toolbelt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ownershipInstaller is an installer over an empty tools dir with bin/ and
// one executable at opt/tool/1/tool, which it returns.
func ownershipInstaller(t *testing.T) (*installer, string) {
	t.Helper()
	in := &installer{toolsDir: t.TempDir(), output: func(string) {}}
	target := filepath.Join(in.optDir(), "tool", "1", "tool")
	if err := os.MkdirAll(filepath.Dir(target), managedDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(in.binDir(), managedDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return in, target
}

// foreignBins are the bin/ entries the engine did not make: each is left
// exactly as found when an install or removal meets it.
var foreignBins = map[string]func(t *testing.T, path string){
	"regular file": func(t *testing.T, path string) {
		if err := os.WriteFile(path, []byte("hand-installed"), 0o755); err != nil {
			t.Fatal(err)
		}
	},
	"directory": func(t *testing.T, path string) {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	},
	"link elsewhere": func(t *testing.T, path string) {
		if err := os.Symlink("/usr/bin/env", path); err != nil {
			t.Fatal(err)
		}
	},
	"link to the tools dir": func(t *testing.T, path string) {
		if err := os.Symlink(filepath.Join(filepath.Dir(filepath.Dir(path)), "go", "bin", "x"), path); err != nil {
			t.Fatal(err)
		}
	},
}

func TestLinkBin_RefusesAnEntryItDidNotMake(t *testing.T) {
	for name, put := range foreignBins {
		t.Run(name, func(t *testing.T) {
			in, target := ownershipInstaller(t)
			link := filepath.Join(in.binDir(), "tool")
			put(t, link)
			before, _ := os.Lstat(link)

			err := in.linkBin("tool", target)

			if err == nil || !strings.Contains(err.Error(), "bin/tool is not a link into this engine's opt, npm or python tree") {
				t.Errorf("linkBin over a %s = %v, want a refusal naming tool", name, err)
			}
			if after, aerr := os.Lstat(link); aerr != nil || after.Mode() != before.Mode() || after.Size() != before.Size() {
				t.Errorf("bin/tool after the refusal = %v, %v, want it as it was (%v)", after, aerr, before)
			}
		})
	}
}

func TestLinkBin_ReplacesItsOwnLinks(t *testing.T) {
	for name, old := range map[string]func(in *installer) string{
		"absent":   func(*installer) string { return "" },
		"opt link": func(in *installer) string { return filepath.Join(in.optDir(), "tool", "0", "tool") },
		"npm link": func(in *installer) string { return filepath.Join(npmBinDir(in.toolsDir), "tool") },
		"pip link": func(in *installer) string { return filepath.Join(pythonBinDir(in.toolsDir), "tool") },
		"dangling": func(in *installer) string { return filepath.Join(in.optDir(), "gone", "1", "tool") },
		"relative": func(*installer) string { return filepath.Join("..", "opt", "tool", "0", "tool") },
	} {
		t.Run(name, func(t *testing.T) {
			in, target := ownershipInstaller(t)
			link := filepath.Join(in.binDir(), "tool")
			if prev := old(in); prev != "" {
				if err := os.Symlink(prev, link); err != nil {
					t.Fatal(err)
				}
			}

			if err := in.linkBin("tool", target); err != nil {
				t.Fatalf("linkBin: %v", err)
			}
			if got, err := os.Readlink(link); err != nil || got != target {
				t.Errorf("bin/tool -> %q, %v, want %q", got, err, target)
			}
			entries, _ := os.ReadDir(in.binDir())
			if len(entries) != 1 {
				t.Errorf("bin/ holds %d entries, want only tool (no temp link left)", len(entries))
			}
		})
	}
}

// TestLinkDeclaredBins_ClaimsEveryNameFirst: a refused second name leaves
// the first name's old link in place.
func TestLinkDeclaredBins_ClaimsEveryNameFirst(t *testing.T) {
	in, target := ownershipInstaller(t)
	old := filepath.Join(in.optDir(), "tool", "0", "a")
	if err := os.Symlink(old, filepath.Join(in.binDir(), "a")); err != nil {
		t.Fatal(err)
	}
	foreignBins["regular file"](t, filepath.Join(in.binDir(), "b"))
	versDir := filepath.Dir(target)
	bins := []declaredBin{{name: "a", rel: "tool"}, {name: "b", rel: "tool"}}

	if _, err := in.linkDeclaredBins(versDir, bins); err == nil {
		t.Fatal("linkDeclaredBins published over a foreign bin/b")
	}
	if got, _ := os.Readlink(filepath.Join(in.binDir(), "a")); got != old {
		t.Errorf("bin/a -> %q, want the old link %q kept", got, old)
	}
}

func TestUninstall_RefusesAnEntryItDidNotMake(t *testing.T) {
	for name, put := range foreignBins {
		t.Run(name, func(t *testing.T) {
			in, _ := ownershipInstaller(t)
			link := filepath.Join(in.binDir(), "tool")
			put(t, link)

			err := in.uninstall(t.Context(), "tool", &Tool{Source: "aqua:o/tool"}, &ToolStatus{InstalledVersion: "1", Bins: []string{"tool"}})

			if err == nil || !strings.Contains(err.Error(), "bin/tool is not a link into this engine's opt, npm or python tree") {
				t.Errorf("uninstall over a %s = %v, want a refusal naming tool", name, err)
			}
			if _, err := os.Lstat(link); err != nil {
				t.Errorf("bin/tool after the refusal: %v, want it kept", err)
			}
			if _, err := os.Stat(filepath.Join(in.optDir(), "tool")); err != nil {
				t.Errorf("opt/tool after the refusal: %v, want nothing removed", err)
			}
		})
	}
}

// TestUninstall_RemovesDirectBackendOutput: go, cargo and manual installs
// write their binary into bin/ themselves, so that file is theirs to remove.
func TestUninstall_RemovesDirectBackendOutput(t *testing.T) {
	for _, source := range []string{"go:example.com/tool", "cargo:tool", SourceManual} {
		t.Run(source, func(t *testing.T) {
			in, _ := ownershipInstaller(t)
			link := filepath.Join(in.binDir(), "tool")
			foreignBins["regular file"](t, link)

			if err := in.uninstall(t.Context(), "tool", &Tool{Source: source}, &ToolStatus{InstalledVersion: "1", Bins: []string{"tool"}}); err != nil {
				t.Fatalf("uninstall: %v", err)
			}
			if _, err := os.Lstat(link); !os.IsNotExist(err) {
				t.Errorf("bin/tool after uninstall: %v, want removed", err)
			}
		})
	}
}

func TestUninstall_RefusesARecordedPath(t *testing.T) {
	in, _ := ownershipInstaller(t)
	outside := filepath.Join(in.toolsDir, "keep")
	foreignBins["regular file"](t, outside)

	err := in.uninstall(t.Context(), "tool", &Tool{Source: SourceManual}, &ToolStatus{InstalledVersion: "1", Bins: []string{"../keep"}})

	if err == nil {
		t.Error("uninstall accepted a recorded bin name with a separator")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Errorf("file outside bin/ after uninstall: %v, want kept", err)
	}
}

// TestUninstall_LeavesALinkAnotherToolTook: tool and other both publish x and
// other linked it last, so removing tool keeps other's command.
func TestUninstall_LeavesALinkAnotherToolTook(t *testing.T) {
	in, _ := ownershipInstaller(t)
	link := filepath.Join(in.binDir(), "x")
	other := filepath.Join(in.optDir(), "other", "1", "x")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}

	if err := in.uninstall(t.Context(), "tool", &Tool{Source: "aqua:o/tool"}, &ToolStatus{InstalledVersion: "1", Bins: []string{"x"}}); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if got, err := os.Readlink(link); err != nil || got != other {
		t.Errorf("bin/x -> %q, %v, want other's link %q kept", got, err, other)
	}
	if _, err := os.Lstat(filepath.Join(in.optDir(), "tool")); !os.IsNotExist(err) {
		t.Errorf("opt/tool after uninstall: %v, want removed", err)
	}
}
