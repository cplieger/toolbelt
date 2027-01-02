package toolbelt

import (
	"context"
	"errors"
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
	"time"
)

// releaseFixture serves tool's releases as raw files, keyed on version, and
// answers the highest version as the latest.
func releaseFixture(t *testing.T, files map[string]string, versionArgs ...string) (*http.Client, *Catalog) {
	t.Helper()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := filepath.Base(r.URL.Path)
		if base == "latest" {
			newest := slices.Max(slices.Collect(maps.Keys(files)))
			fmt.Fprintf(w, `{"tag_name":%q,"assets":[{"name":"tool_%s.raw"}]}`, newest, strings.TrimPrefix(newest, "v"))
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
		"a missing library of another command": {
			update:     "#!/bin/sh\necho \"${0%/*}/tool-part: error while loading shared libraries: libfoo.so.1\" >&2; exit 127",
			wantReason: "cannot execute: bin/tool-part: error while loading shared libraries: libfoo.so.1",
			wantLog:    "the probe did not run",
		},
		"a launcher that says what it starts": {
			update:     "#!/bin/sh\necho \"+ tool-real --version\" >&2; echo \"tool-real: not found\" >&2; exit 127",
			wantReason: "ended with exit status 127, and the installed version ends it without an error",
			wantLog:    "bin/tool --version ended with exit status 127",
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
			if want := `msg=tools.version.refused detail="A version failed its check and is not installed." tool=tool version=v2.0.0 reason="` + tc.wantLog; !strings.Contains(logged.String(), want) {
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
			fmt.Fprint(w, `{"tag_name":"v2.0.0","assets":[{"name":"tool_2.0.0.tar.gz"}]}`)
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

// A version that crashes on its start and a tool that ends --version with an
// error by habit both answer with an error status; the version in use tells
// which, unless the answer names the argument it does not know.
func TestUpdate_AnErrorStatusIsHeldAgainstTheInstalledVersion(t *testing.T) {
	const (
		knows   = "#!/bin/sh\necho tool"
		crashes = "#!/bin/sh\necho 'Error: no such module' >&2; exit 1"
		refuses = "#!/bin/sh\necho 'flag provided but not defined: -version' >&2; exit 2"
		missing = "#!/bin/sh\nexit 127"
	)
	for name, tc := range map[string]struct {
		old, update, want string
		versionArgs       []string
		reason            string
		breaks            string // the installed file afterwards
	}{
		"the working one answers it":        {old: knows, update: crashes, want: "v1.0.0", reason: "bin/tool --version ended with exit status 1, and the installed version ends it without an error"},
		"neither knows the argument":        {old: refuses, update: refuses, want: "v2.0.0"},
		"the update became stricter":        {old: knows, update: refuses, want: "v2.0.0"},
		"the installed one crashes too":     {old: crashes, update: crashes, want: "v2.0.0"},
		"the installed one cannot start":    {old: knows, breaks: missing, update: crashes, want: "v2.0.0"},
		"the update answers it":             {old: crashes, update: knows, want: "v2.0.0"},
		"both answer it":                    {old: knows, update: knows, want: "v2.0.0"},
		"a crash that prints a build path":  {old: "#!/bin/sh\necho tool 1.0.0", update: "#!/bin/sh\necho 'panicked at /build/tool-2.0.0/src/main.rs' >&2; exit 101", versionArgs: []string{"--version"}, want: "v1.0.0", reason: "ended with exit status 101"},
		"a wrapper whose program died":      {old: refuses, update: "#!/bin/sh\necho 'Segmentation fault' >&2; exit 139", want: "v1.0.0", reason: "cannot execute: Segmentation fault"},
		"a wrapper that may not run it":     {old: refuses, update: "#!/bin/sh\necho 'tool: Permission denied' >&2; exit 126", want: "v1.0.0", reason: "cannot execute: tool: Permission denied"},
		"a status that only looks like one": {old: refuses, update: "#!/bin/sh\necho 'unknown option' >&2; exit 255", want: "v2.0.0"},
	} {
		t.Run(name, func(t *testing.T) {
			client, cat := releaseFixture(t, map[string]string{"v1.0.0": tc.old, "v2.0.0": tc.update}, tc.versionArgs...)
			e := newTestEngineClient(t, cat, client, nil)
			addFixtureTool(t, e, "tool", "v1.0.0", false)
			if tc.breaks != "" {
				installed, err := filepath.EvalSymlinks(filepath.Join(e.binDir(), "tool"))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(installed, []byte(tc.breaks), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			jv, err := e.Update()
			if err != nil {
				t.Fatalf("Update: %v", err)
			}
			final := waitJob(t, e, jv.ID)
			if got := mustState(t, e.store).Tools["tool"].InstalledVersion; got != tc.want {
				t.Errorf("installed version = %s, want %s (%s %s)", got, tc.want, final.State, final.Error)
			}
			if refused := tc.want == "v1.0.0"; refused != (final.State == JobFailed) || !strings.Contains(final.Error, tc.reason) {
				t.Errorf("update job = %s %q, want %q", final.State, final.Error, tc.reason)
			}
		})
	}
}

// TestCheckStaged_ACancelledCheckPublishesNothing pins that a check cut off
// while it asks the installed version is no pass.
func TestCheckStaged_ACancelledCheckPublishesNothing(t *testing.T) {
	client, cat := releaseFixture(t, map[string]string{"v1.0.0": "#!/bin/sh\necho tool"})
	e := newTestEngineClient(t, cat, client, nil)
	addFixtureTool(t, e, "tool", "v1.0.0", false)
	asked := filepath.Join(t.TempDir(), "asked")
	installed, err := filepath.EvalSymlinks(filepath.Join(e.binDir(), "tool"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, []byte("#!/bin/sh\n: > '"+asked+"'; exec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tool"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(asked); err == nil {
				cancel()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	if err := e.checkStaged(ctx, "tool", &Tool{Source: "aqua:o/tool", Version: "v2.0.0"}, dir, []string{"tool"}); !errors.Is(err, context.Canceled) {
		t.Errorf("checkStaged = %v, want the cancellation", err)
	}
}

// Both spellings of the install folder are left out of an answer, up to the
// end of the path alone.
func TestWithoutTreePaths(t *testing.T) {
	tree := t.TempDir()
	link := filepath.Join(t.TempDir(), "tools")
	if err := os.MkdirAll(filepath.Join(tree, "opt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tree, link); err != nil {
		t.Fatal(err)
	}
	e := newTestEngine(t, nil)
	e.inst.toolsDir = link
	for out, want := range map[string]string{
		link + "/opt/tool/v2.0.0/cli.js:12":               ":12",
		"file://" + tree + "/opt/tool/v2.0.0/cli.js:12":   "file://:12",
		"(" + tree + "/opt/tool/v2.0.0/cli.js) 1.0":       "() 1.0",
		link + "/opt/tool/current/tool:2.0.0":             ":2.0.0",
		"/elsewhere/opt/tool/v2.0.0/cli.js version 2.0.0": "/elsewhere/opt/tool/v2.0.0/cli.js version 2.0.0",
	} {
		if got := e.withoutTreePaths(out); got != want {
			t.Errorf("withoutTreePaths(%q) = %q, want %q", out, got, want)
		}
	}
}
