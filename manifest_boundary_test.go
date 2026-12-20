package toolbelt

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNpmRefGrammar checks validNpmRef against validate-npm-package-name's
// own cases (test/index.js): a name it accepts for an existing package is
// accepted, a name it refuses is refused. The one deliberate difference is
// package.json's 214-character limit, which it reports only as a warning.
func TestNpmRefGrammar(t *testing.T) {
	long := strings.Repeat("a", 214)
	for _, ref := range []string{
		"validate-npm-package-name", "some-package", "example.com", "under_score",
		"period.js", "123numeric", "crazy!", "@npm/thingy", "@npm-zors/money!time.js",
		"@user/node_modules", "@user/-package", "@user/_package", "@user/http",
		"http", "process", "CAPITAL-LETTERS", "@team/_helper", long,
	} {
		if !validNpmRef(ref) {
			t.Errorf("validNpmRef(%q) = false, want true", ref)
		}
	}
	for _, ref := range []string{
		"", ".start-with-period", "@npm/.", "@npm/..", "@npm/.package",
		"_start-with-underscore", "-start-with-hyphen", "--start-with-double-hyphen",
		"contain:colons", " leading-space", "trailing-space ", "s/l/a/s/h/e/s",
		"node_modules", "favicon.ico", "FAVICON.ICO", "@/x", "@s/", "a@1", "@s/a/b",
		"@s/a b", long + "a",
	} {
		if validNpmRef(ref) {
			t.Errorf("validNpmRef(%q) = true, want false", ref)
		}
	}
}

// TestGoRefGrammar checks validGoRef against golang.org/x/mod/module's
// checkPathTests: an import path whose first element CheckPath accepts as a
// module host.
func TestGoRefGrammar(t *testing.T) {
	for _, ref := range []string{
		"x.y/z", "x.y", "x..y/z", "x.y-/z", "x.y/z/v0", "x.y/z/v2.0", "x.y/z++",
		"x.y/z_", "x.y/z~", "x.y/x.foo", "golang.org/x/tools/gopls",
	} {
		if !validGoRef(ref) {
			t.Errorf("validGoRef(%q) = false, want true", ref)
		}
	}
	for _, ref := range []string{
		"", "x.y/\xffz", "/x.y/z", "x./z", ".x/z", "-x/z", "x.y/z/../../w",
		"x.y//z", "x.y/z/", "X.y/z", "_x.y/z", "x.y_/z", "x.y~/z", "x.y+/z",
		"x.y@/z", "x.y:/z", "example/x", "bad_.example/pkg",
	} {
		if validGoRef(ref) {
			t.Errorf("validGoRef(%q) = true, want false", ref)
		}
	}
}

// TestStoredRowWithBadSourceIsReportedNotEchoed pins the manifest boundary:
// a row whose source fails its kind's grammar is refused by every read and
// write, reported as tools.<name>.source with the grammar, never quoted,
// never installed, and the file is left as the operator wrote it.
func TestStoredRowWithBadSourceIsReportedNotEchoed(t *testing.T) {
	const marker = "MARKER"
	const want = "tools.tool.source: npm source must be npm:<package> with a valid npm package name"
	bad := fmt.Appendf(nil, `{"version":%d,"tools":{"tool":{"source":"npm:https://h.invalid/%s","version":"1","pin":true}}}`,
		ManifestVersion, marker)
	check := func(t *testing.T, where string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s accepted the row", where)
		}
		if !errors.Is(err, ErrManifestInvalid) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s = %v, want ErrManifestInvalid naming %q", where, err, want)
		}
		assertNoMarker(t, marker, map[string]string{where: err.Error()})
	}

	t.Run("parse and write", func(t *testing.T) {
		_, err := ParseManifest(bad)
		check(t, "ParseManifest", err)
		dir := t.TempDir()
		check(t, "WriteManifest", WriteManifest(dir, bad))
		if _, err := os.Stat(filepath.Join(dir, manifestFile)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("WriteManifest wrote the refused document: %v", err)
		}
	})
	t.Run("seed", func(t *testing.T) {
		dir := t.TempDir()
		seed, err := ParseManifest([]byte(fmt.Sprintf(`{"version":%d}`, ManifestVersion)))
		if err != nil {
			t.Fatal(err)
		}
		seed.Tools["tool"] = Tool{Source: "npm:https://h.invalid/" + marker}
		_, err = New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Seed: seed})
		check(t, "New with the seed", err)
	})
	t.Run("start", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, manifestFile), bad, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools")})
		check(t, "New", err)
	})
	t.Run("hand edit under a running engine", func(t *testing.T) {
		e := newTestEngineClient(t, nil, offlineClient(), nil)
		logs := captureLogs(e)
		path := filepath.Join(e.configDir, manifestFile)
		if err := os.WriteFile(path, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		held, err := e.Inventory()
		if err != nil {
			t.Fatalf("Inventory before the sync = %v, want the applied manifest", err)
		}
		if len(held.Tools) != 0 {
			t.Errorf("Inventory before the sync = %+v, want the applied manifest without the row", held.Tools)
		}
		_, err = e.SyncManifest(bad, SeenUnreadable)
		check(t, "SyncManifest", err)
		_, err = e.Inventory()
		check(t, "Inventory", err)
		_, err = e.store.LoadManifest()
		check(t, "LoadManifest", err)
		_, err = e.Install("tool")
		check(t, "Install", err)
		check(t, "ReplaceManifest", e.ReplaceManifest(bad, nil))
		check(t, "MutateManifest", e.store.MutateManifest(func(*Manifest) error { return nil }))
		job, err := e.Update("tool")
		if err != nil {
			t.Fatal(err)
		}
		final := waitJob(t, e, job.ID)
		deliverEveryView(e)
		if final.State != JobFailed || !strings.Contains(final.Error, want) {
			t.Errorf("Update job = %+v, want it failed naming %q", final, want)
		}
		assertNoMarker(t, marker, map[string]string{
			"update error":  final.Error,
			"update output": strings.Join(final.OutputTail, "\n"),
			"logger":        strings.Join(logs.all(), "\n"),
		})
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, bad) {
			t.Errorf("tools.json = %q, %v, want the hand edit left as written", got, err)
		}
		if st := mustState(t, e.store); len(st.Tools) != 0 {
			t.Errorf("state = %+v, want nothing installed", st.Tools)
		}
	})
}
