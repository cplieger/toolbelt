package toolbelt

import (
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// releaseFixture serves tool's releases as raw files, keyed on version, and
// answers the highest version as the latest.
func releaseFixture(t *testing.T, files map[string]string, versionArgs ...string) (*http.Client, *Catalog) {
	t.Helper()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := filepath.Base(r.URL.Path)
		if base == "latest" {
			fmt.Fprintf(w, `{"tag_name":%q}`, slices.Max(slices.Collect(maps.Keys(files))))
			return
		}
		file, ok := files["v"+strings.TrimSuffix(strings.TrimPrefix(base, "tool_"), ".raw")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(file))
	}))
	return srv.Client(), &Catalog{Entries: map[string]CatalogEntry{"tool": {
		Name: "tool", Source: "aqua:o/tool", VersionArgs: versionArgs,
		Aqua: &AquaPackage{
			Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "tool",
			Asset: "tool_{{trimV .Version}}.raw", Format: formatRaw, Files: []AquaFile{{Name: "tool"}},
		},
	}}}
}

func runTool(e *Engine, name string) string {
	out, err := exec.Command(filepath.Join(e.binDir(), name), "--version").CombinedOutput()
	if err != nil {
		return err.Error() + ": " + string(out)
	}
	return strings.TrimSpace(string(out))
}

func TestUpdate_AVersionThatFailsItsInstallCheckLeavesTheWorkingOne(t *testing.T) {
	cases := map[string]struct {
		update      string
		versionArgs []string
		wantReason  string
		wantLog     string
	}{
		"a missing library": {
			update:     "#!/bin/sh\necho \"$0: error while loading shared libraries: libfoo.so.1\" >&2; exit 127",
			wantReason: "cannot execute: bin/tool: error while loading shared libraries: libfoo.so.1",
			wantLog:    "the probe did not run",
		},
		"another processor": {
			update:     "\x7fELF",
			wantReason: "cannot execute bin/tool",
			wantLog:    "cannot execute bin/tool: ",
		},
		"its own path for an answer": {
			update: "#!/bin/sh\necho \"$0: unknown flag\"", versionArgs: []string{"--version"},
			wantReason: `recorded version is "v2.0.0"`,
			wantLog:    "the probe did not report the recorded version",
		},
		"its own folder for an answer": {
			update: "#!/bin/sh\nd=${0%/*}\necho \"${d##*/}\"", versionArgs: []string{"--version"},
			wantReason: `recorded version is "v2.0.0"`,
			wantLog:    "the probe did not report the recorded version",
		},
		"the file it crashed in for an answer": {
			update: "#!/bin/sh\necho \"$(readlink -f \"$0\"):12\" >&2; echo 'Error: no such module' >&2; exit 1", versionArgs: []string{"--version"},
			wantReason: `recorded version is "v2.0.0"`,
			wantLog:    "the probe did not report the recorded version",
		},
		"another version": {
			update: "#!/bin/sh\necho tool 9.9.9", versionArgs: []string{"--version"},
			wantReason: `reported "tool 9.9.9"`,
			wantLog:    "the probe did not report the recorded version",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			client, cat := releaseFixture(t, map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1.0.0", "v2.0.0": tc.update}, tc.versionArgs...)
			e := newTestEngineClient(t, cat, client, nil)
			addFixtureTool(t, e, "tool", "v1.0.0", false)
			var logged strings.Builder
			e.log = slog.New(slog.NewTextHandler(&logged, nil))

			jv, err := e.Update()
			if err != nil {
				t.Fatalf("Update: %v", err)
			}
			if final := waitJob(t, e, jv.ID); final.State != JobFailed || !strings.Contains(final.Error, tc.wantReason) {
				t.Errorf("update job = %s %q, want failed with %q", final.State, final.Error, tc.wantReason)
			}

			if got := runTool(e, "tool"); got != "tool 1.0.0" {
				t.Errorf("bin/tool answers %q, want the version that worked", got)
			}
			if want := `version not installed" tool=tool version=v2.0.0 reason="` + tc.wantLog; !strings.Contains(logged.String(), want) {
				t.Errorf("log = %q, want a line with %q", logged.String(), want)
			}
			st := mustState(t, e.store).Tools["tool"]
			if st.InstalledVersion != "v1.0.0" || !strings.Contains(st.LastError, tc.wantReason) {
				t.Errorf("state = %s, last_error %q, want v1.0.0 and %q", st.InstalledVersion, st.LastError, tc.wantReason)
			}
			trees, err := os.ReadDir(filepath.Join(e.inst.optDir(), "tool"))
			if err != nil {
				t.Fatal(err)
			}
			if len(trees) != 1 || trees[0].Name() != "v1.0.0" {
				t.Errorf("opt/tool holds %v, want v1.0.0 alone", trees)
			}
		})
	}
}

// An interrupted reinstall can leave the only copy of a version in its backup.
func TestInstall_ARefusedReinstallRecoversTheBackup(t *testing.T) {
	files := map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1.0.0"}
	client, cat := releaseFixture(t, files)
	e := newTestEngineClient(t, cat, client, nil)
	addFixtureTool(t, e, "tool", "v1.0.0", false)
	live := filepath.Join(e.inst.optDir(), "tool", "v1.0.0")
	if err := os.Rename(live, residue(live, backupSuffix)); err != nil {
		t.Fatal(err)
	}
	files["v1.0.0"] = "#!/bin/sh\nexit 127"

	job, err := e.Install("tool")
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if final := waitJob(t, e, job.ID); final.State != JobFailed {
		t.Errorf("install = %s, want failed", final.State)
	}
	if got := runTool(e, "tool"); got != "tool 1.0.0" {
		t.Errorf("bin/tool answers %q, want the version the backup held", got)
	}
}

// A multi-call program picks its command by the name it is started as, so the
// check before publishing must start it as bin/ will.
func TestInstall_TheStagedCheckStartsAProgramByItsPublishedName(t *testing.T) {
	archive := tarGz(t, map[string]string{"tool-linux": "#!/bin/sh\n[ \"${0##*/}\" = tool ] || exit 127\necho tool 1.0.0\n"})
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
	cat := &Catalog{Entries: map[string]CatalogEntry{"tool": {Name: "tool", Source: "aqua:o/tool", Aqua: &AquaPackage{
		Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "tool",
		Asset: "tool.tar.gz", Format: "tar.gz", Files: []AquaFile{{Name: "tool", Src: "tool-linux"}},
	}}}}
	e := newTestEngineClient(t, cat, srv.Client(), nil)
	addFixtureTool(t, e, "tool", "v1.0.0", false)
	if got := runTool(e, "tool"); got != "tool 1.0.0" {
		t.Errorf("bin/tool answers %q, want tool 1.0.0", got)
	}
}

// A command that calls another one of its version by name must find that one,
// not the version still published, or nothing on a first install.
func TestUpdate_AStagedCommandFindsTheCommandsOfItsOwnVersion(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := filepath.Base(r.URL.Path)
		if base == "latest" {
			fmt.Fprint(w, `{"tag_name":"v2.0.0"}`)
			return
		}
		version := strings.TrimSuffix(strings.TrimPrefix(base, "tool_"), ".tar.gz")
		_, _ = w.Write(tarGz(t, map[string]string{
			"tool":      "#!/bin/sh\nexec tool-part\n",
			"tool-part": "#!/bin/sh\necho tool " + version + "\n",
		}))
	}))
	cat := &Catalog{Entries: map[string]CatalogEntry{"tool": {
		Name: "tool", Source: "aqua:o/tool", VersionArgs: []string{"--version"},
		Aqua: &AquaPackage{
			Type: aquaTypeGitHubRelease, RepoOwner: "o", RepoName: "tool",
			Asset: "tool_{{trimV .Version}}.tar.gz", Format: "tar.gz", Files: []AquaFile{{Name: "tool"}, {Name: "tool-part"}},
		},
	}}}
	e := newTestEngineClient(t, cat, srv.Client(), nil)
	addFixtureTool(t, e, "tool", "v1.0.0", false)
	jv, err := e.Update()
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if final := waitJob(t, e, jv.ID); final.State != JobDone {
		t.Errorf("update job = %s %q, want done", final.State, final.Error)
	}
	if got := mustState(t, e.store).Tools["tool"].InstalledVersion; got != "v2.0.0" {
		t.Errorf("installed version = %s, want v2.0.0", got)
	}
}

// A probe can name a command another tool publishes, which no staged tree holds.
func TestInstall_AProbeOutsideTheVersionIsLeftToTheLastCheck(t *testing.T) {
	client, cat := releaseFixture(t, map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1.0.0"})
	e := newTestEngineClient(t, cat, client, nil)
	addManual(t, e, "helper", nil)
	job, err := e.Add(t.Context(), &AddRequest{Name: "tool", Version: "v1.0.0", Probe: "helper"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if final := waitJob(t, e, job.ID); final.State != JobDone {
		t.Errorf("install = %s %q, want done", final.State, final.Error)
	}
}

// Where no version_args are known, a version that crashes on its start and a
// tool that never knew --version both answer with an error status; the version
// in use tells which.
func TestUpdate_AnErrorStatusIsHeldAgainstTheInstalledVersion(t *testing.T) {
	const (
		knows   = "#!/bin/sh\necho tool"
		crashes = "#!/bin/sh\necho 'Error: no such module' >&2; exit 1"
		refuses = "#!/bin/sh\n[ \"$1\" = --version ] || exit 0; echo 'unknown flag: --version' >&2; exit 2"
	)
	for name, tc := range map[string]struct{ old, update, want string }{
		"the working one answers it":    {old: knows, update: crashes, want: "v1.0.0"},
		"neither knows the argument":    {old: refuses, update: refuses, want: "v2.0.0"},
		"the installed one crashes too": {old: crashes, update: crashes, want: "v2.0.0"},
		"the update answers it":         {old: crashes, update: knows, want: "v2.0.0"},
		"both answer it":                {old: knows, update: knows, want: "v2.0.0"},
	} {
		t.Run(name, func(t *testing.T) {
			client, cat := releaseFixture(t, map[string]string{"v1.0.0": tc.old, "v2.0.0": tc.update})
			e := newTestEngineClient(t, cat, client, nil)
			addFixtureTool(t, e, "tool", "v1.0.0", false)
			jv, err := e.Update()
			if err != nil {
				t.Fatalf("Update: %v", err)
			}
			final := waitJob(t, e, jv.ID)
			if got := mustState(t, e.store).Tools["tool"].InstalledVersion; got != tc.want {
				t.Errorf("installed version = %s, want %s", got, tc.want)
			}
			if refused := tc.want == "v1.0.0"; refused != (final.State == JobFailed) {
				t.Errorf("update job = %s %q", final.State, final.Error)
			} else if refused && !strings.Contains(final.Error, "bin/tool --version ended with exit status 1, and the installed version ends it without an error") {
				t.Errorf("update job error = %q, want it to compare both versions", final.Error)
			}
		})
	}
}
