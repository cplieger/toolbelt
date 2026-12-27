package toolbelt

import (
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

// TestNew_WithoutALoggerFollowsTheDefault pins that an app may set its logger
// after New: a line goes to the default of that moment.
func TestNew_WithoutALoggerFollowsTheDefault(t *testing.T) {
	orig := slog.Default()
	t.Cleanup(func() { slog.SetDefault(orig) })
	dir := t.TempDir()
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Seed: &Manifest{Version: ManifestVersion, Tools: map[string]Tool{"x": {Source: SourceManual, Version: "1", Install: "exit 1"}}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	var later lockedBuffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&later, nil)))
	job, err := e.Install("x")
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, e, job.ID)
	if !strings.Contains(later.String(), "toolbelt: job failed") {
		t.Errorf("the later default got %q, want the failed job", later.String())
	}
}

// TestCallbacks_APanicCostsOneCall pins that a fault in the app's callback ends
// neither the job nor the process, and is logged with the callback's name.
func TestCallbacks_APanicCostsOneCall(t *testing.T) {
	var logged lockedBuffer
	dir := t.TempDir()
	e, err := New(&Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(slog.NewTextHandler(&logged, nil)),
		Seed:         &Manifest{Version: ManifestVersion, Tools: map[string]Tool{"x": {Source: SourceManual, Version: "1", Install: `printf '#!/bin/sh\necho x' > "$BIN/x"; chmod +x "$BIN/x"; echo done`}}},
		OnJobChanged: func(*Job) { panic("changed") },
		OnJobOutput:  func(string, []string) { panic("output") },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	job, err := e.Install("x")
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, job.ID); final.State != JobDone {
		t.Errorf("job = %s %q, want it done", final.State, final.Error)
	}
	for _, name := range []string{"callback=OnJobChanged", "callback=OnJobOutput"} {
		if !strings.Contains(logged.String(), name) {
			t.Errorf("log = %q, want %s", logged.String(), name)
		}
	}
}
