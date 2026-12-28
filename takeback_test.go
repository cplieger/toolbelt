package toolbelt

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// versionedNpm has an npm on PATH that installs x at the version it is asked
// for, whose command is what programs holds for that version, and fails for a
// version programs lacks. newest is what the registry calls the latest.
func versionedNpm(t *testing.T, programs map[string]string, newest *string) (e *Engine, argv string) {
	t.Helper()
	dir := t.TempDir()
	argv = filepath.Join(dir, "argv")
	for version, program := range programs {
		if err := os.WriteFile(filepath.Join(dir, version), []byte("#!/bin/sh\n"+program+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\necho \"$*\" >> '" + argv + "'\nfor last; do :; done\nmkdir -p \"$NPM_CONFIG_PREFIX/lib/node_modules/x\"\necho '{}' > \"$NPM_CONFIG_PREFIX/lib/node_modules/x/package.json\"\n" +
		"cp '" + dir + "'/\"${last#x@}\" \"$NPM_CONFIG_PREFIX/bin/x.new\" && mv \"$NPM_CONFIG_PREFIX/bin/x.new\" \"$NPM_CONFIG_PREFIX/bin/x\"\n"
	if err := os.WriteFile(filepath.Join(dir, "npm"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"version":%q}`, *newest)
	}))
	e = newTestEngineClient(t, &Catalog{Entries: map[string]CatalogEntry{}, Backends: map[string]string{SourceNpm: ""}}, srv.Client(), nil)
	job, err := e.Add(t.Context(), &AddRequest{Name: "x", Source: "npm:x", Version: "1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, job.ID); final.State != JobDone {
		t.Fatalf("install = %s %s", final.State, final.Error)
	}
	return e, argv
}

func update(t *testing.T, e *Engine, names ...string) *Job {
	t.Helper()
	job, err := e.Update(names...)
	if err != nil {
		t.Fatal(err)
	}
	return waitJob(t, e, job.ID)
}

// TestUpdate_APackageManagersBrokenVersionIsTakenBack pins the way back from a
// version installed over the working one, and what the job, the row and the next
// updates say.
func TestUpdate_APackageManagersBrokenVersionIsTakenBack(t *testing.T) {
	for name, broken := range map[string]string{
		"it crashes":             "echo 'Error: Cannot find module' >&2; exit 1",
		"it cannot start at all": "echo 'node: not found' >&2; exit 127",
	} {
		t.Run(name, func(t *testing.T) {
			newest := "2.0.0"
			e, argv := versionedNpm(t, map[string]string{"1.0.0": "echo x 1", "2.0.0": broken, "2.0.1": "echo x 2"}, &newest)
			final := update(t, e)
			row := rowOf(t, e)
			if final.State != JobFailed || !strings.Contains(final.Error, "installed 2.0.0 but its install check failed") || !strings.Contains(final.Error, "1.0.0 stays in use") {
				t.Errorf("update = %s %q, want it failed with both halves", final.State, final.Error)
			}
			if got := runTool(e, "x"); got != "x 1" || row.Version != "1.0.0" || row.InstalledVersion != "1.0.0" || !strings.Contains(row.LastError, "2.0.0") {
				t.Errorf("bin/x answers %q, row %s installed %s, last_error %q; want 1.0.0 back with the reason", got, row.Version, row.InstalledVersion, row.LastError)
			}

			calls := len(readArgv(t, argv))
			final = update(t, e)
			if out := strings.Join(final.OutputTail, "\n"); final.State != JobDone || len(readArgv(t, argv)) != calls || !strings.Contains(out, "2.0.0 did not work here on") {
				t.Errorf("the next update = %s after %d more calls of npm, output %q; want it to pass over 2.0.0", final.State, len(readArgv(t, argv))-calls, out)
			}
			if rowOf(t, e).LastError == "" {
				t.Error("the row forgot why it stays at 1.0.0")
			}
			if final = update(t, e, "x"); final.State != JobFailed || len(readArgv(t, argv)) != calls+2 {
				t.Errorf("an update by name = %s after %d more calls, want 2.0.0 tried and taken back again", final.State, len(readArgv(t, argv))-calls)
			}

			newest = "2.0.1"
			if final = update(t, e); final.State != JobDone || rowOf(t, e).InstalledVersion != "2.0.1" || rowOf(t, e).LastError != "" {
				t.Errorf("with 2.0.1 out: %s %q, installed %s; want it taken and the row clean", final.State, final.Error, rowOf(t, e).InstalledVersion)
			}
		})
	}
}

// When the old version cannot be had any more, the job says how to go on.
func TestUpdate_AnOldVersionThatIsGone(t *testing.T) {
	newest := "2.0.0"
	e, _ := versionedNpm(t, map[string]string{"1.0.0": "echo x 1", "2.0.0": "exit 1"}, &newest)
	npm, err := os.ReadFile(filepath.Join(strings.SplitN(os.Getenv("PATH"), string(os.PathListSeparator), 2)[0], "npm"))
	if err != nil || len(npm) == 0 {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(strings.SplitN(os.Getenv("PATH"), string(os.PathListSeparator), 2)[0], "1.0.0")); err != nil {
		t.Fatal(err)
	}
	final := update(t, e)
	if final.State != JobFailed || !strings.Contains(final.Error, "1.0.0 could not be installed again either") || !strings.Contains(final.Error, `set "version": "1.0.0" and "pin": true`) {
		t.Errorf("update = %s %q, want both failures and the way by hand", final.State, final.Error)
	}
	if got := rowOf(t, e); got.InstalledVersion != "2.0.0" || got.LastError == "" {
		t.Errorf("row = %s, last_error %q; want what is really there", got.InstalledVersion, got.LastError)
	}
}

// A refused download leaves the row at the version in use, so no later pass
// tries to install the refused one.
func TestUpdate_ARefusedDownloadLeavesTheRow(t *testing.T) {
	client, cat := releaseFixture(t, map[string]string{"v1.0.0": "#!/bin/sh\necho tool", "v2.0.0": "#!/bin/sh\nexit 1"})
	e := newTestEngineClient(t, cat, client, nil)
	addFixtureTool(t, e, "tool", "v1.0.0", false)
	if final := update(t, e); final.State != JobFailed || !strings.Contains(final.Error, "v1.0.0 stays in use") {
		t.Errorf("update = %s %q, want it failed and the old version named", final.State, final.Error)
	}
	if got := rowOf(t, e); got.Version != "v1.0.0" || got.InstalledVersion != "v1.0.0" || got.LastError == "" {
		t.Errorf("row = %s, installed %s, last_error %q; want v1.0.0 with the reason", got.Version, got.InstalledVersion, got.LastError)
	}
	if final := update(t, e); final.State != JobDone {
		t.Errorf("the next update = %s %q, want it to pass over v2.0.0", final.State, final.Error)
	}
}

// What was refused is tried again after a week, or once the person changed what
// can make it work.
func TestToolStatus_RefusedUntil(t *testing.T) {
	now := time.Date(2027, 1, 8, 0, 0, 0, 0, time.UTC)
	refused := Tool{Source: "npm:x", Version: "2.0.0"}
	st := ToolStatus{Refused: RefusedVersion{At: now.Add(-6 * day), Choice: refusalOf(&refused)}}
	row := Tool{Source: "npm:x", Version: "1.0.0"}
	if got := st.refusedUntil(&row, "2.0.0", now); !got.Equal(now.Add(day)) {
		t.Errorf("refused until %s, want one more day", got)
	}
	for name, tc := range map[string]struct {
		row     Tool
		version string
		now     time.Time
	}{
		"another version":     {row, "2.0.1", now},
		"a week later":        {row, "2.0.0", now.Add(day)},
		"scripts are allowed": {Tool{Source: "npm:x", Version: "1.0.0", AllowScripts: true}, "2.0.0", now},
		"another command":     {Tool{Source: "npm:x", Version: "1.0.0", VersionArgs: []string{"version"}}, "2.0.0", now},
	} {
		if got := st.refusedUntil(&tc.row, tc.version, tc.now); !got.IsZero() {
			t.Errorf("%s: refused until %s, want it tried", name, got)
		}
	}
}
