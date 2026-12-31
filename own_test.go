package toolbelt

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// ownSource serves the app's own tool at each version of files, until it is
// down.
type ownSource struct {
	files  map[string]string
	client *http.Client
	root   string
	down   bool
	engine *Engine
}

func newOwnSource(t *testing.T, files map[string]string) *ownSource {
	t.Helper()
	s := &ownSource{files: files, root: t.TempDir()}
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		file, ok := s.files[filepath.Base(filepath.Dir(r.URL.Path))]
		if !ok || s.down {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, file)
	}))
	s.client = srv.Client()
	return s
}

func sha256Of(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (s *ownSource) tool(version string) OwnTool {
	return OwnTool{
		Description: "the app's engine", Version: version, VersionArgs: []string{"--version"},
		Digests: map[string]string{runtime.GOARCH: sha256Of(s.files[version])},
		Package: AquaPackage{Type: aquaTypeHTTP, URL: "https://dl.example.com/{{.Version}}/kiro-{{.Arch}}", Format: formatRaw, Files: []AquaFile{{Name: "kiro"}}},
	}
}

func (s *ownSource) toolsDir() string { return filepath.Join(s.root, "tools") }

// start is the app's next start, after the end of the one before. It wants kiro as
// own says.
func (s *ownSource) start(t *testing.T, own OwnTool) *Engine {
	t.Helper()
	if s.engine != nil {
		shutdownForTest(t, s.engine)
	}
	e, err := New(&Config{ConfigDir: s.root, ToolsDir: s.toolsDir(), Own: map[string]OwnTool{"kiro": own}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	e.client, e.inst.client, e.own.inst.client = s.client, s.client, s.client
	s.engine = e
	return e
}

func (s *ownSource) installed(t *testing.T, version string) *Engine {
	t.Helper()
	e := s.start(t, s.tool(version))
	if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Fatal(err)
	}
	return e
}

func kiro(version string) string { return "#!/bin/sh\necho kiro " + version + "\n" }

// wantOwn checks which version works, where, and what bin/ leads to.
func wantOwn(t *testing.T, e *Engine, version string) Installed {
	t.Helper()
	got, ok, err := e.Installed(t.Context(), "kiro")
	path := filepath.Join(e.toolsDir, "own", "kiro", version, "kiro")
	if err != nil || !ok || got != (Installed{Version: version, Path: path}) {
		t.Fatalf("Installed = %+v, %v, %v; want %s at %s", got, ok, err, version, path)
	}
	if target, err := os.Readlink(filepath.Join(e.binDir(), "kiro")); err != nil || target != path {
		t.Errorf("bin/kiro leads to %s, %v; want %s", target, err, path)
	}
	return got
}

func ownRow(t *testing.T, e *Engine) OwnToolInfo {
	t.Helper()
	inv, err := e.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Own) != 1 {
		t.Fatalf("Own = %+v, want one tool", inv.Own)
	}
	return inv.Own[0]
}

func TestOwn_IsInstalledAndListedApart(t *testing.T) {
	src := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")})
	e := src.start(t, src.tool("1.0.0"))
	if _, ok, err := e.Installed(t.Context(), "kiro"); ok || err != nil {
		t.Errorf("Installed before = %v, %v; want none", ok, err)
	}
	if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Fatal(err)
	}
	wantOwn(t, e, "1.0.0")
	if got, want := ownRow(t, e), (OwnToolInfo{Name: "kiro", Description: "the app's engine", Version: "1.0.0", InstalledVersion: "1.0.0"}); got != want {
		t.Errorf("Inventory = %+v, want %+v", got, want)
	}
	inv, err := e.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(inv.Tools, func(row ToolInfo) bool { return row.Name == "kiro" }) {
		t.Error("the app's tool stands among the person's")
	}
	for _, file := range []string{e.store.manifestPath, e.store.statePath} {
		if data, err := os.ReadFile(file); err != nil && !errors.Is(err, os.ErrNotExist) || strings.Contains(string(data), "kiro") {
			t.Errorf("%s = %s, %v; want no word of it", filepath.Base(file), data, err)
		}
	}
	jobs := len(allJobs(e))
	if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil || len(allJobs(e)) != jobs {
		t.Errorf("asked again: %v after %d more jobs, want nothing to do", err, len(allJobs(e))-jobs)
	}
	if _, _, err := e.Installed(t.Context(), "nobody"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Installed of another name = %v, want ErrNotFound", err)
	}
}

func allJobs(e *Engine) []*Job {
	_, _, recent := e.Jobs()
	return recent
}

// Nothing a person's files hold keeps the app's tool from being installed.
func TestOwn_InstallsBesideBrokenFiles(t *testing.T) {
	for name, tc := range map[string]struct{ file, text string }{
		"tools.json":       {"tools.json", `{"version":2,"tools":{`},
		"tools-state.json": {"tools-state.json", `{"tools":`},
	} {
		t.Run(name, func(t *testing.T) {
			src := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")})
			file := filepath.Join(src.root, tc.file)
			if err := os.WriteFile(file, []byte(tc.text), 0o600); err != nil {
				t.Fatal(err)
			}
			e := src.start(t, src.tool("1.0.0"))
			if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil {
				t.Fatal(err)
			}
			wantOwn(t, e, "1.0.0")
			if data, err := os.ReadFile(file); err != nil || string(data) != tc.text {
				t.Errorf("%s = %s, %v; want the person's bytes", tc.file, data, err)
			}
		})
	}
}

// TestOwn_ANewVersionThatCannotBeHad pins what stays in use for each reason a new
// version does not come, and what the app and the person are told.
func TestOwn_ANewVersionThatCannotBeHad(t *testing.T) {
	for name, tc := range map[string]struct{ file, digest, want string }{
		"it is not there":                           {want: "HTTP 404"},
		"it is another file":                        {file: kiro("2.0.0"), digest: sha256Of("another"), want: "the app states SHA-256 " + sha256Of("another")[7:]},
		"it does not start":                         {file: "#!/bin/sh\nexit 127\n", want: "failed its install check"},
		"it ends with an error":                     {file: kiro("2.0.0") + "exit 3\n", want: "it ended with exit status 3"},
		"it says another version":                   {file: kiro("3.0.0"), want: "failed its install check"},
		"it crashes and names a file of its folder": {file: "#!/bin/sh\necho \"Cannot find module '$TREE/own/kiro/2.0.0/lib/main.js'\"\nexit 1\n", want: "failed its install check"},
	} {
		t.Run(name, func(t *testing.T) {
			src := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")})
			src.installed(t, "1.0.0")
			if tc.file != "" {
				src.files["2.0.0"] = strings.ReplaceAll(tc.file, "$TREE", src.toolsDir())
			}
			own := src.tool("2.0.0")
			if tc.digest != "" {
				own.Digests = map[string]string{runtime.GOARCH: tc.digest}
			}
			e := src.start(t, own)
			err := e.EnsureInstalled(t.Context(), "kiro")
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "1.0.0 stays in use") {
				t.Errorf("EnsureInstalled = %v, want %q and what stays", err, tc.want)
			}
			wantOwn(t, e, "1.0.0")
			if row := ownRow(t, e); row.Version != "2.0.0" || row.InstalledVersion != "1.0.0" || !strings.Contains(row.LastError, tc.want) {
				t.Errorf("Inventory = %+v, want both versions and the reason", row)
			}
		})
	}
}

// The version in use is broken on disk and cannot be had again, so the one before
// serves until it can.
func TestOwn_TheVersionBeforeComesBack(t *testing.T) {
	src := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0"), "2.0.0": kiro("2.0.0")})
	src.installed(t, "1.0.0")
	e := src.installed(t, "2.0.0")
	if err := os.WriteFile(wantOwn(t, e, "2.0.0").Path, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	src.down = true
	if err := e.EnsureInstalled(t.Context(), "kiro"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("EnsureInstalled = %v, want what kept 2.0.0 away", err)
	}
	wantOwn(t, e, "1.0.0")
	next := src.start(t, src.tool("3.0.0"))
	if err := next.EnsureInstalled(t.Context(), "kiro"); err == nil {
		t.Error("EnsureInstalled of a version that is nowhere = nil")
	}
	wantOwn(t, next, "1.0.0")
	src.files["2.0.0"], src.down = kiro("2.0.0"), false
	e = src.start(t, src.tool("2.0.0"))
	if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Errorf("EnsureInstalled once it can be had = %v", err)
	}
	wantOwn(t, e, "2.0.0")
	if row := ownRow(t, e); row.LastError != "" {
		t.Errorf("last_error = %q after the repair, want none", row.LastError)
	}
}

// damage is what can happen to an installed program.
var damage = map[string]func(path string) error{
	"it is empty":                  func(path string) error { return os.WriteFile(path, nil, 0o755) },
	"it is gone":                   os.Remove,
	"it lost the right to execute": func(path string) error { return os.Chmod(path, 0o644) },
}

func TestOwn_ADamagedProgramIsInstalledAgain(t *testing.T) {
	for name, harm := range damage {
		t.Run(name, func(t *testing.T) {
			e := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")}).installed(t, "1.0.0")
			if err := harm(wantOwn(t, e, "1.0.0").Path); err != nil {
				t.Fatal(err)
			}
			if got, ok, err := e.Installed(t.Context(), "kiro"); ok || err != nil {
				t.Errorf("Installed = %+v, %v, %v; want none", got, ok, err)
			}
			if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil {
				t.Fatal(err)
			}
			wantOwn(t, e, "1.0.0")
		})
	}
}

// A start of the app deletes nothing while the version it wants is not there yet:
// the engine does not know which of the others works.
func TestOwn_AStartKeepsWhatCanStandIn(t *testing.T) {
	src := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0"), "2.0.0": kiro("2.0.0")})
	src.installed(t, "1.0.0")
	e := src.installed(t, "2.0.0")
	if err := os.WriteFile(wantOwn(t, e, "2.0.0").Path, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	next := src.start(t, src.tool("3.0.0"))
	if err := next.EnsureInstalled(t.Context(), "kiro"); err == nil {
		t.Error("EnsureInstalled of a version that is nowhere = nil")
	}
	wantOwn(t, next, "1.0.0")
	src.files["3.0.0"] = kiro("3.0.0")
	src.installed(t, "3.0.0")
	src.start(t, src.tool("3.0.0"))
	if _, err := os.Stat(filepath.Join(src.toolsDir(), "own", "kiro", "1.0.0")); err != nil {
		t.Errorf("the version that stood in: %v, want it kept beside 3.0.0", err)
	}
	if _, err := os.Stat(filepath.Join(src.toolsDir(), "own", "kiro", "2.0.0")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the broken version: %v, want it gone", err)
	}
}

// A program that was killed from outside, or that the machine had no room to
// start, says nothing about itself, and the next question is a new one.
func TestOwn_AKillFromOutsideIsNoVerdict(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "kill")
	program := func(version string) string {
		return "#!/bin/sh\n[ -e '" + flag + version + "' ] && kill -KILL $$\necho kiro " + version + "\n"
	}
	src := newOwnSource(t, map[string]string{"1.0.0": program("1.0.0"), "2.0.0": program("2.0.0")})
	src.installed(t, "1.0.0")
	e := src.installed(t, "2.0.0")
	touch := func(version string) {
		t.Helper()
		if err := os.WriteFile(flag+version, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		// The check of an unchanged file is not repeated.
		path := filepath.Join(src.toolsDir(), "own", "kiro", version, "kiro")
		now := time.Now()
		if err := os.Chtimes(path, now, now); err != nil {
			t.Fatal(err)
		}
	}
	jobs := len(allJobs(e))
	touch("2.0.0")
	if got, ok, err := e.Installed(t.Context(), "kiro"); ok || err == nil || !strings.Contains(err.Error(), "kiro 2.0.0 is on disk, but could not be checked") {
		t.Errorf("Installed = %+v, %v, %v; want no other version and the reason", got, ok, err)
	}
	if err := e.EnsureInstalled(t.Context(), "kiro"); err == nil || len(allJobs(e)) != jobs {
		t.Errorf("EnsureInstalled = %v after %d jobs, want the reason and no job", err, len(allJobs(e))-jobs)
	}
	if err := os.Remove(flag + "2.0.0"); err != nil {
		t.Fatal(err)
	}
	wantOwn(t, e, "2.0.0")

	// The same for the older version, once the wanted one is broken.
	touch("1.0.0")
	if err := os.WriteFile(filepath.Join(src.toolsDir(), "own", "kiro", "2.0.0", "kiro"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := e.Installed(t.Context(), "kiro"); ok || err == nil || !strings.Contains(err.Error(), "kiro 1.0.0 is on disk") {
		t.Errorf("Installed = %+v, %v, %v; want the older one named", got, ok, err)
	}
	if row := ownRow(t, e); row.InstalledVersion != "" || !strings.Contains(row.LastError, "kiro 1.0.0 is on disk") {
		t.Errorf("Inventory = %+v, want no version and the reason", row)
	}
	if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Errorf("EnsureInstalled = %v, want 2.0.0 installed again", err)
	}
	wantOwn(t, e, "2.0.0")
}

// The archive of an older version can be laid out in another way than the wanted
// one, which Package describes.
func TestOwn_AnOlderLayoutIsFound(t *testing.T) {
	old := newOwnSource(t, map[string]string{"1.0.0": string(tarGz(t, map[string]string{"kirocli/bin/kiro": kiro("1.0.0")}))})
	own := old.tool("1.0.0")
	own.Package.Format, own.Package.Files = "tar.gz", []AquaFile{{Name: "kiro", Src: "kirocli/bin/kiro"}}
	if err := old.start(t, own).EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Fatal(err)
	}
	next := own
	next.Version, next.Package.Files = "2.0.0", []AquaFile{{Name: "kiro", Src: "bin/kiro"}}
	e := old.start(t, next)
	if err := e.EnsureInstalled(t.Context(), "kiro"); err == nil || !strings.Contains(err.Error(), "1.0.0 stays in use") {
		t.Errorf("EnsureInstalled = %v, want 1.0.0 named", err)
	}
	if got, ok, err := e.Installed(t.Context(), "kiro"); err != nil || !ok || got.Version != "1.0.0" {
		t.Errorf("Installed = %+v, %v, %v; want 1.0.0", got, ok, err)
	}
}

// Where New refuses, the app can still ask what is on disk.
func TestInstalledOwn_WithoutAnEngine(t *testing.T) {
	src := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")})
	want := wantOwn(t, src.installed(t, "1.0.0"), "1.0.0")
	npm := filepath.Join(src.toolsDir(), "npm")
	if err := os.RemoveAll(npm); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(npm, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{ConfigDir: src.root, ToolsDir: src.toolsDir(), Own: map[string]OwnTool{"kiro": src.tool("1.0.0")}}
	if _, err := New(cfg); err == nil {
		t.Fatal("New over a file in the place of a folder = nil, want it refused")
	}
	if got, ok, err := InstalledOwn(t.Context(), cfg, "kiro"); err != nil || !ok || got != want {
		t.Errorf("InstalledOwn = %+v, %v, %v; want %+v", got, ok, err, want)
	}
	if _, _, err := InstalledOwn(t.Context(), cfg, "nobody"); !errors.Is(err, ErrNotFound) {
		t.Errorf("InstalledOwn of another name = %v, want ErrNotFound", err)
	}
	if _, _, err := InstalledOwn(t.Context(), &Config{}, "kiro"); err == nil {
		t.Error("InstalledOwn without folders = nil")
	}
}

func TestInstalled_AfterShutdown(t *testing.T) {
	e := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")}).installed(t, "1.0.0")
	shutdownForTest(t, e)
	if _, ok, err := e.Installed(t.Context(), "kiro"); ok || !errors.Is(err, ErrShuttingDown) {
		t.Errorf("Installed = %v, %v; want ErrShuttingDown", ok, err)
	}
}

// The app's link is no sign of a person's tool that was never installed.
func TestOwn_IsNotTakenForAPersonsTool(t *testing.T) {
	e := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")}).installed(t, "1.0.0")
	seedManifest(t, e, map[string]Tool{"kiro": {Source: SourceManual, Version: "9", Install: "exit 1"}})
	inv, err := e.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Tools) != 1 || inv.Tools[0].Installed {
		t.Errorf("the person's row = %+v, want it not installed", inv.Tools)
	}
}

// Without VersionArgs the program is asked for its --version, and the answer
// counts all the same.
func TestOwn_TheVersionIsAlwaysChecked(t *testing.T) {
	src := newOwnSource(t, map[string]string{"1.0.0": kiro("7.0.0")})
	own := src.tool("1.0.0")
	own.VersionArgs = nil
	if err := src.start(t, own).EnsureInstalled(t.Context(), "kiro"); err == nil || !strings.Contains(err.Error(), "failed its install check") {
		t.Errorf("EnsureInstalled = %v, want another version refused", err)
	}
}

// A script of a person that writes the command itself gets the name, and does not
// write through the link into the app's program.
func TestOwn_AScriptThatWritesTheSameCommand(t *testing.T) {
	e := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")}).installed(t, "1.0.0")
	path := wantOwn(t, e, "1.0.0").Path
	job, err := e.Add(t.Context(), &AddRequest{Name: "kiro", Source: SourceManual, Version: "9", Install: "printf '#!/bin/sh\\necho mine\\n' > \"$BIN/kiro\"; chmod +x \"$BIN/kiro\""})
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, job.ID); final.State != JobDone {
		t.Fatalf("the script = %s %s", final.State, final.Error)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != kiro("1.0.0") {
		t.Errorf("the app's program = %q, %v; want it untouched", data, err)
	}
	if got := runTool(e, "kiro"); got != "mine" {
		t.Errorf("bin/kiro answers %q, want the person's", got)
	}
}

// Looking changes nothing on disk, so a page that asks again and again does not
// start the program each time.
func TestInstalled_RunsTheProgramOnce(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	program := "#!/bin/sh\necho >> '" + ran + "'\necho kiro 1.0.0\n"
	e := newOwnSource(t, map[string]string{"1.0.0": program}).installed(t, "1.0.0")
	wantOwn(t, e, "1.0.0")
	before, err := os.ReadFile(ran)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		wantOwn(t, e, "1.0.0")
		ownRow(t, e)
	}
	if after, err := os.ReadFile(ran); err != nil || len(after) != len(before) {
		t.Errorf("the program ran %d more times, %v; want none", len(after)-len(before), err)
	}
}

// An app that goes back to a version that is still on disk needs no network.
func TestOwn_AVersionOnDiskIsTakenFromThere(t *testing.T) {
	src := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0"), "2.0.0": kiro("2.0.0")})
	one := src.tool("1.0.0")
	src.installed(t, "1.0.0")
	src.installed(t, "2.0.0")
	src.down = true
	e := src.start(t, one)
	if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Fatal(err)
	}
	wantOwn(t, e, "1.0.0")
}

// TestOwn_WhatStaysOnDisk pins that no folder goes while the app runs, and that a
// start keeps the wanted version and the one used last.
func TestOwn_WhatStaysOnDisk(t *testing.T) {
	src := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0"), "2.0.0": kiro("2.0.0"), "3.0.0": kiro("3.0.0")})
	folders := func() string {
		dirents, err := os.ReadDir(filepath.Join(src.toolsDir(), "own", "kiro"))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, d := range dirents {
			names = append(names, d.Name())
		}
		return strings.Join(names, " ")
	}
	src.installed(t, "1.0.0")
	src.installed(t, "2.0.0")
	src.installed(t, "1.0.0") // the app goes back, so this is the one used last
	if err := os.Mkdir(filepath.Join(src.toolsDir(), "own", "kiro", ".3.0.0.staging"), 0o755); err != nil {
		t.Fatal(err)
	}
	src.installed(t, "3.0.0")
	if got := folders(); got != ".3.0.0.staging 1.0.0 2.0.0 3.0.0" && got != "1.0.0 2.0.0 3.0.0" {
		t.Errorf("own/kiro holds %s while the app runs, want nothing gone", got)
	}
	src.start(t, src.tool("3.0.0"))
	if got := folders(); got != "1.0.0 3.0.0" {
		t.Errorf("own/kiro holds %s after the next start, want the wanted version and the one used last", got)
	}
}

// TestOwn_TheNameInBin pins whose link the engine takes over, and that the app's
// path never depends on it.
func TestOwn_TheNameInBin(t *testing.T) {
	const mine = "#!/bin/sh\necho mine\n"
	for name, tc := range map[string]struct {
		plant func(t *testing.T, tools string)
		taken bool
	}{
		"a link the pin package left": {func(t *testing.T, tools string) {
			link(t, filepath.Join(tools, "kiro-versions", "0.9.0", "kiro"), filepath.Join(tools, "bin", "kiro"))
		}, true},
		"a tool of the person": {func(t *testing.T, tools string) {
			link(t, filepath.Join(tools, "opt", "kiro", "9", "kiro"), filepath.Join(tools, "bin", "kiro"))
		}, false},
		"a file of the person": {func(t *testing.T, tools string) {
			if err := os.WriteFile(filepath.Join(tools, "bin", "kiro"), []byte(mine), 0o755); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			src := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")})
			e := src.start(t, src.tool("1.0.0"))
			tc.plant(t, src.toolsDir())
			before, _ := os.ReadFile(filepath.Join(e.binDir(), "kiro"))
			if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil {
				t.Fatal(err)
			}
			got, ok, err := e.Installed(t.Context(), "kiro")
			if err != nil || !ok || got.Version != "1.0.0" {
				t.Errorf("Installed = %+v, %v, %v; want 1.0.0", got, ok, err)
			}
			after, err := os.ReadFile(filepath.Join(e.binDir(), "kiro"))
			if err != nil {
				t.Fatal(err)
			}
			if taken := string(after) == kiro("1.0.0"); taken != tc.taken || !taken && string(after) != string(before) {
				t.Errorf("bin/kiro = %q, want it taken over: %v", after, tc.taken)
			}
			jobs := len(allJobs(e))
			if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil || len(allJobs(e)) != jobs {
				t.Errorf("asked again: %v after %d more jobs, want nothing to do", err, len(allJobs(e))-jobs)
			}
		})
	}
}

func link(t *testing.T, target, at string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("#!/bin/sh\necho mine\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, at); err != nil {
		t.Fatal(err)
	}
}

// A person's tool with the same command gets the name in bin/, and gives it back
// when it goes.
func TestOwn_APersonsToolWithTheSameCommand(t *testing.T) {
	src := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")})
	e := src.installed(t, "1.0.0")
	in := e.inst
	theirs := filepath.Join(e.inst.optDir(), "kiro", "9", "kiro")
	if err := os.MkdirAll(filepath.Dir(theirs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := in.linkBin("kiro", theirs); err != nil {
		t.Fatalf("the person's install = %v, want the name", err)
	}
	if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(filepath.Join(e.binDir(), "kiro")); err != nil || target != theirs {
		t.Errorf("bin/kiro leads to %s, %v; want the person's", target, err)
	}
	if err := os.Remove(filepath.Join(e.binDir(), "kiro")); err != nil {
		t.Fatal(err)
	}
	if err := e.EnsureInstalled(t.Context(), "kiro"); err != nil {
		t.Fatal(err)
	}
	wantOwn(t, e, "1.0.0")
}

// Installed answers while another job runs.
func TestInstalled_WhileAJobRuns(t *testing.T) {
	e := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0")}).installed(t, "1.0.0")
	job, err := e.Add(t.Context(), &AddRequest{Name: "slow", Source: SourceManual, Version: "1", Install: "exec sleep 60"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the job runs", func() bool { active, _, _ := e.Jobs(); return active != nil && active.State == JobRunning })
	wantOwn(t, e, "1.0.0")
	e.CancelJob(job.ID)
	waitJob(t, e, job.ID)
}

// A program that does not answer in time says nothing about itself: the engine
// neither goes back to an older version nor downloads it again.
func TestOwn_ABusyMachine(t *testing.T) {
	t.Parallel()
	src := newOwnSource(t, map[string]string{"1.0.0": kiro("1.0.0"), "2.0.0": kiro("2.0.0")})
	src.installed(t, "1.0.0")
	e := src.installed(t, "2.0.0")
	if err := os.WriteFile(wantOwn(t, e, "2.0.0").Path, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	jobs := len(allJobs(e))
	if err := e.EnsureInstalled(t.Context(), "kiro"); err == nil || !strings.Contains(err.Error(), errProbeTimeout.Error()) || len(allJobs(e)) != jobs {
		t.Errorf("EnsureInstalled = %v after %d jobs, want the answer that did not come and no job", err, len(allJobs(e))-jobs)
	}
}

func TestNew_RefusesAnOwnToolThatIsNotFixed(t *testing.T) {
	src := &ownSource{files: map[string]string{"1.0.0": kiro("1.0.0")}}
	for name, tc := range map[string]struct {
		change func(*OwnTool)
		want   string
	}{
		"no version":               {func(o *OwnTool) { o.Version = "" }, "needs a version"},
		"no digest":                {func(o *OwnTool) { o.Digests = nil }, "needs the digest"},
		"another machine's digest": {func(o *OwnTool) { o.Digests = map[string]string{"mips": o.Digests[runtime.GOARCH]} }, "for " + runtime.GOARCH},
		"a digest without a name":  {func(o *OwnTool) { o.Digests = map[string]string{runtime.GOARCH: strings.Repeat("a", 64)} }, "as sha256:"},
		"a short digest":           {func(o *OwnTool) { o.Digests = map[string]string{runtime.GOARCH: "sha256:abcd"} }, "64 hex digits"},
		"no download":              {func(o *OwnTool) { o.Package = AquaPackage{} }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			own := src.tool("1.0.0")
			tc.change(&own)
			_, err := New(&Config{ConfigDir: t.TempDir(), ToolsDir: t.TempDir(), Own: map[string]OwnTool{"kiro": own}})
			if err == nil || !strings.Contains(err.Error(), `Own["kiro"]`) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("New = %v, want the tool and %q", err, tc.want)
			}
		})
	}
}
