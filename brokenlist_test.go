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

// A person who gives up on the file and deletes it gets the seed, but not in the
// moment an editor needs to put a new one there.
func TestNew_ADeletedBrokenListBecomesTheSeed(t *testing.T) {
	e, file, _ := brokenEngine(t)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if usable, absent, err := e.store.recheck(false); usable || !absent || err != nil {
		t.Errorf("the first look at an absent file: usable %v, absent %v, %v; want it only noted", usable, absent, err)
	}
	until(t, "the seed is written", func() bool {
		data, err := os.ReadFile(file)
		return err == nil && strings.Contains(string(data), "seeded")
	})
}

func TestShutdown_EndsTheWatchOfABrokenList(t *testing.T) {
	e, _, _ := brokenEngine(t)
	shutdownForTest(t, e)
}
