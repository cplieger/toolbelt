package toolbelt

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// brokenEngine starts an engine over a tools.json with a syntax error, where
// the manual tool a is installed already.
func brokenEngine(t *testing.T) (e *Engine, file string, logged *lockedBuffer) {
	t.Helper()
	orig := brokenListPoll
	t.Cleanup(func() { brokenListPoll = orig })
	brokenListPoll = 20 * time.Millisecond
	dir := t.TempDir()
	file = filepath.Join(dir, manifestFile)
	if err := os.WriteFile(file, []byte(`{"version":2,"tools":{"a":{"source":"manual"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "tools", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tools", "bin", "a"), []byte("#!/bin/sh\necho a\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, stateFile), []byte(`{"tools":{"a":{"installed_version":"1","bins":["a"],"updated_at":"2027-01-01T00:00:00Z"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	logged = &lockedBuffer{}
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(slog.NewTextHandler(logged, nil)), Seed: &Manifest{Version: ManifestVersion, Tools: map[string]Tool{"seeded": {Source: SourceManual, Version: "1", Install: "true", Disabled: true}}}})
	if err != nil {
		t.Fatalf("New over a broken tools.json = %v, want an engine", err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	return e, file, logged
}

// problemAtStart starts an engine over the tools.json in dir and is what it says
// about the file.
func problemAtStart(t *testing.T, dir string) error {
	t.Helper()
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools")})
	if err != nil {
		t.Fatalf("New = %v, want an engine that waits for the repair", err)
	}
	defer shutdownForTest(t, e)
	return e.ManifestProblem()
}

// until waits for ok, for at most ten seconds.
func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within ten seconds: %s", what)
		}
	}
}

// TestNew_ABrokenListChangesNothing pins what an engine over a refused
// tools.json answers, and that neither a call nor a job touches what is there.
func TestNew_ABrokenListChangesNothing(t *testing.T) {
	e, file, logged := brokenEngine(t)
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ManifestProblem(); !errors.Is(err, ErrManifestInvalid) || !strings.Contains(err.Error(), manifestFile) {
		t.Errorf("ManifestProblem = %v, want ErrManifestInvalid with the file's name", err)
	}
	if _, err := e.Inventory(); !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("Inventory = %v, want ErrManifestInvalid", err)
	}
	if _, err := e.Add(t.Context(), &AddRequest{Name: "b", Source: SourceManual, Version: "1", Install: "true"}); !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("Add = %v, want ErrManifestInvalid", err)
	}
	if err := e.SetSettings(Settings{MinReleaseAgeDays: 1}); !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("SetSettings = %v, want ErrManifestInvalid", err)
	}
	if job, err := e.Update(); err == nil {
		if final := waitJob(t, e, job.ID); final.State != JobFailed || !strings.Contains(final.Error, manifestFile) {
			t.Errorf("update = %s %q, want it failed for the list", final.State, final.Error)
		}
	}
	if job, _, err := e.Reconcile(ReconcileFull); err == nil && job != nil {
		if final := waitJob(t, e, job.ID); final.State != JobFailed {
			t.Errorf("reconcile = %s, want it failed", final.State)
		}
	}
	if after, err := os.ReadFile(file); err != nil || string(after) != string(before) {
		t.Errorf("tools.json = %s, %v; want the person's bytes", after, err)
	}
	if _, err := os.Stat(filepath.Join(e.binDir(), "a")); err != nil {
		t.Errorf("the installed tool: %v, want it left alone", err)
	}
	if !strings.Contains(logged.String(), "level=ERROR") || !strings.Contains(logged.String(), "nothing is installed, changed or removed until it is repaired") {
		t.Errorf("log = %q, want one error for the list", logged.String())
	}
}

// TestNew_ARepairedListIsTakenUp pins that the engine goes on by itself.
func TestNew_ARepairedListIsTakenUp(t *testing.T) {
	e, file, _ := brokenEngine(t)
	if err := os.WriteFile(file, []byte(`{"version":2,"tools":{"b":{"source":"manual","version":"1","install":"printf '#!/bin/sh\\necho b' > \"$BIN/b\"; chmod +x \"$BIN/b\"","uninstall":"rm \"$BIN/b\""}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	until(t, "the tool of the repaired list is installed", func() bool {
		inv, err := e.Inventory()
		return err == nil && len(inv.Tools) == 1 && inv.Tools[0].Name == "b" && inv.Tools[0].Installed
	})
	if err := e.ManifestProblem(); err != nil {
		t.Errorf("ManifestProblem = %v, want none", err)
	}
}

// A person can move the file away to repair it. Nothing is removed meanwhile, and
// the repaired one is taken up when it comes back.
func TestNew_ABrokenListThatIsGoneIsWaitedFor(t *testing.T) {
	e, file, _ := brokenEngine(t)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if e.store.recheck() {
			t.Fatal("an absent file is taken for a repaired one")
		}
	}
	if err := e.ManifestProblem(); !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("ManifestProblem = %v, want what was wrong with the file that is gone", err)
	}
	if _, err := os.Stat(filepath.Join(e.binDir(), "a")); err != nil {
		t.Errorf("the installed tool: %v, want it left alone", err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("tools.json: %v, want no seed written", err)
	}
	if err := os.WriteFile(file, []byte(`{"version":2,"tools":{"a":{"source":"manual","version":"1","install":"true"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	until(t, "the file that came back is used", func() bool { return e.ManifestProblem() == nil })
	inv, err := e.Inventory()
	if err != nil || len(inv.Tools) != 1 || !inv.Tools[0].Installed {
		t.Errorf("Inventory = %+v, %v; want the tool a as it was", inv, err)
	}
}

func TestShutdown_EndsTheWatchOfABrokenList(t *testing.T) {
	e, _, _ := brokenEngine(t)
	shutdownForTest(t, e)
}

// A mistake that comes while the app runs is told once, and so is its repair,
// whichever call reads the file.
func TestManifest_AMistakeWhileTheAppRunsIsTold(t *testing.T) {
	var logged strings.Builder
	dir := t.TempDir()
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(slog.NewTextHandler(&logged, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer shutdownForTest(t, e)
	file := filepath.Join(dir, "tools.json")
	good, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	reads := []func(){
		func() { _ = e.ManifestProblem() },
		func() { _, _ = e.Inventory() },
		func() { _, _ = e.Patch("nobody", PatchRequest{}) },
	}
	for i, read := range reads {
		read()
		if err := os.WriteFile(file, []byte(`{"version":2,"tools":{`), 0o600); err != nil {
			t.Fatal(err)
		}
		read()
		read()
		if got := strings.Count(logged.String(), "the last good one counts until it is repaired"); got != i+1 {
			t.Errorf("round %d: the mistake was told %d times, want once each", i, got)
		}
		if err := os.WriteFile(file, good, 0o600); err != nil {
			t.Fatal(err)
		}
		read()
		read()
		if got := strings.Count(logged.String(), "tools.json can be used again"); got != i+1 {
			t.Errorf("round %d: the repair was told %d times, want once each", i, got)
		}
	}
}
