package toolbelt

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeNpm puts an npm on PATH that notes its arguments and installs x at
// 1.0.0 with a dependency tree. x starts only when its script was allowed.
func fakeNpm(t *testing.T) (argv string) {
	t.Helper()
	dir := t.TempDir()
	argv = filepath.Join(dir, "argv")
	script := `#!/bin/sh
echo "$*" >> ` + argv + `
m="$NPM_CONFIG_PREFIX/lib/node_modules"
pkg() { mkdir -p "$m/$1"; echo "$2" > "$m/$1/package.json"; }
pkg x '{"scripts":{"postinstall":"node install.js"}}'
pkg x/node_modules/@scope/native '{"scripts":{"install":"make"}}'
pkg x/node_modules/@scope/native/node_modules/deep '{"scripts":{"preinstall":"true"}}'
pkg x/node_modules/gyp '{"name":"gyp"}'; touch "$m/x/node_modules/gyp/binding.gyp"
pkg x/node_modules/prebuilt '{"gypfile":false}'; touch "$m/x/node_modules/prebuilt/binding.gyp"
pkg x/node_modules/plain '{"scripts":{"prepare":"tsc","test":"true"}}'
pkg x/node_modules/broken '{'
pkg x/node_modules/capital '{"scripts":{"postInstall":"true"}}'
pkg x/node_modules/odd '{"scripts":{"preinstall":false,"postinstall":"true"}}'
pkg x/node_modules/mark "$(printf '\357\273\277{"scripts":{"install":"true"}}')"
pkg other '{"scripts":{"postinstall":"true"}}'
mkdir -p "$m/x/test/node_modules-like"; echo '{"scripts":{"install":"true"}}' > "$m/x/test/package.json"
ln -sfn ../../other "$m/x/node_modules/linked"
answer='kill -9 $$'
case "$*" in *--ignore-scripts=false*) answer='echo x 1.0.0';; esac
printf '#!/bin/sh\n%s\n' "$answer" > "$NPM_CONFIG_PREFIX/bin/x"; chmod +x "$NPM_CONFIG_PREFIX/bin/x"
`
	if err := os.WriteFile(filepath.Join(dir, "npm"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argv
}

var scripted = []string{"@scope/native", "deep", "gyp", "mark", "odd", "x"}

func npmEngine(t *testing.T, allow bool) *Engine {
	t.Helper()
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{}, Backends: map[string]string{SourceNpm: ""}})
	if err := e.store.MutateManifest(func(m *Manifest) error {
		m.Tools["x"] = Tool{Source: "npm:x", Version: "1.0.0", AllowScripts: allow}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestInstallNpm_RunsScriptsOnlyWhereTheyAreAllowed(t *testing.T) {
	for name, tc := range map[string]struct {
		allow   bool
		args    string
		skipped []string
	}{
		"not allowed": {false, "--ignore-scripts=true --script-shell=/bin/true x@1.0.0", scripted},
		"allowed":     {true, "--ignore-scripts=false --dangerously-allow-all-scripts x@1.0.0", nil},
	} {
		t.Run(name, func(t *testing.T) {
			argv := fakeNpm(t)
			var out []string
			in := &installer{toolsDir: t.TempDir(), output: func(line string) { out = append(out, line) }}
			if err := os.MkdirAll(in.binDir(), 0o755); err != nil {
				t.Fatal(err)
			}
			bins, skipped, err := in.installNpm(t.Context(), "x", &Tool{Version: "1.0.0", AllowScripts: tc.allow}, nil)
			if err != nil || !slices.Equal(bins, []string{"x"}) || !slices.Equal(skipped, tc.skipped) {
				t.Errorf("installNpm = %q, %q, %v; want x and %q", bins, skipped, err, tc.skipped)
			}
			if got, want := readArgv(t, argv), []string{"install -g --prefix " + in.npmDir() + " " + tc.args}; !slices.Equal(got, want) {
				t.Errorf("npm argv = %q, want %q", got, want)
			}
			if told := strings.Contains(strings.Join(out, "\n"), "the install scripts of @scope/native, deep, gyp, mark, odd, x did not run"); told != !tc.allow {
				t.Errorf("output = %q, naming the packages: %v, want %v", out, told, !tc.allow)
			}
		})
	}
}

// TestPatch_AllowScripts pins the way a person takes after a tool did not
// start: the row names the packages, and allowing them installs it again.
func TestPatch_AllowScripts(t *testing.T) {
	fakeNpm(t)
	e := npmEngine(t, false)
	job, err := e.Install("x")
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, job.ID); final.State != JobFailed || !strings.Contains(final.Error, "x") {
		t.Fatalf("install without scripts = %s %q, want it failed", final.State, final.Error)
	}
	row := func() ToolInfo {
		t.Helper()
		inv, err := e.Inventory()
		if err != nil {
			t.Fatal(err)
		}
		return inv.Tools[0]
	}
	if got := row(); got.Installed || !slices.Equal(got.SkippedScripts, scripted) || !strings.Contains(got.LastError, "the install scripts of @scope/native, deep, gyp, mark, odd, x did not run: set allow_scripts") {
		t.Errorf("row = installed %v, skipped %q, last error %q; want the packages named", got.Installed, got.SkippedScripts, got.LastError)
	}
	yes := true
	job, err = e.Patch("x", PatchRequest{AllowScripts: &yes})
	if err != nil || job == nil {
		t.Fatalf("Patch(allow_scripts) = %v, %v, want an install job", job, err)
	}
	if final := waitJob(t, e, job.ID); final.State != JobDone {
		t.Fatalf("install with scripts = %s %q, want done", final.State, final.Error)
	}
	if got := row(); !got.Installed || !got.AllowScripts || len(got.SkippedScripts) != 0 || got.LastError != "" {
		t.Errorf("row = %+v, want it installed with no script skipped", got)
	}
	if job, err := e.Patch("x", PatchRequest{AllowScripts: &yes}); err != nil || job != nil {
		t.Errorf("Patch(the same) = %v, %v, want no job", job, err)
	}
}

// TestInventory_NamesSkippedScripts pins the hint on a row that works anyway.
func TestInventory_NamesSkippedScripts(t *testing.T) {
	fakeNpm(t)
	e := npmEngine(t, true)
	job, err := e.Install("x")
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, e, job.ID)
	if err := e.store.setToolStatus("x", func(s *ToolStatus) { s.SkippedScripts = scripted }); err != nil {
		t.Fatal(err)
	}
	inv, err := e.Inventory()
	if err != nil || !slices.Equal(inv.Tools[0].SkippedScripts, scripted) {
		t.Errorf("Inventory = %+v, %v; want skipped_scripts %q", inv, err, scripted)
	}
}

// TestReconcile_AppliesAHandEditOfAllowScripts pins that an edit of the file is
// carried out, and that a row installed before the field existed is left alone.
func TestReconcile_AppliesAHandEditOfAllowScripts(t *testing.T) {
	argv := fakeNpm(t)
	e := npmEngine(t, true)
	job, err := e.Install("x")
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, e, job.ID)
	reconcile := func(allow bool) int {
		t.Helper()
		if err := e.store.MutateManifest(func(m *Manifest) error {
			row := m.Tools["x"]
			row.AllowScripts = allow
			m.Tools["x"] = row
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		before := len(readArgv(t, argv))
		job, _, err := e.Reconcile(ReconcileMissing)
		if err != nil {
			t.Fatal(err)
		}
		waitJob(t, e, job.ID)
		return len(readArgv(t, argv)) - before
	}
	if got := reconcile(true); got != 0 {
		t.Errorf("npm ran %d times for an unchanged row, want none", got)
	}
	if got := reconcile(false); got != 1 {
		t.Errorf("npm ran %d times after the edit, want once", got)
	}
}

func TestAllowScripts_IsRefusedWhereItMeansNothing(t *testing.T) {
	e := newTestEngine(t, nil)
	addManual(t, e, "m", nil)
	yes := true
	_, patch := e.Patch("m", PatchRequest{AllowScripts: &yes})
	_, add := e.Add(t.Context(), &AddRequest{Name: "ruff", Source: "pip:ruff", Version: "1.0.0", AllowScripts: true})
	_, parse := ParseManifest([]byte(`{"version":2,"tools":{"x":{"source":"go:example.com/x","allow_scripts":true}}}`))
	for name, err := range map[string]error{"Patch": patch, "Add": add, "ParseManifest": parse} {
		if err == nil || !strings.Contains(err.Error(), "allow_scripts applies only to npm: sources") {
			t.Errorf("%s = %v, want the refusal", name, err)
		}
	}
}

// TestUninstallNpm_RunsNoScript pins the switch at both uninstalls: a tool a
// person removes, and one whose link could not be made.
func TestUninstallNpm_RunsNoScript(t *testing.T) {
	want := func(in *installer) string { return "uninstall -g --prefix " + in.npmDir() + " --ignore-scripts=true x" }
	t.Run("a removed tool", func(t *testing.T) {
		argv := fakeNpm(t)
		e := npmEngine(t, true)
		job, err := e.Install("x")
		if err != nil {
			t.Fatal(err)
		}
		waitJob(t, e, job.ID)
		if job, _, err = e.Remove("x"); err != nil {
			t.Fatal(err)
		}
		waitJob(t, e, job.ID)
		if got := readArgv(t, argv); got[len(got)-1] != want(e.inst) {
			t.Errorf("npm argv = %q, want %q last", got, want(e.inst))
		}
	})
	t.Run("a name that is taken", func(t *testing.T) {
		argv := fakeNpm(t)
		in := &installer{toolsDir: t.TempDir(), output: func(string) {}}
		mkdirs(t, filepath.Join(in.binDir(), "x"))
		if _, _, err := in.installNpm(t.Context(), "x", &Tool{Version: "1.0.0"}, nil); err == nil {
			t.Fatal("installNpm over a foreign bin/x = nil, want a refusal")
		}
		if got := readArgv(t, argv); got[len(got)-1] != want(in) {
			t.Errorf("npm argv = %q, want %q last", got, want(in))
		}
	})
}
