package toolbelt

import (
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	wantLogged(t, &later, "toolbelt: job failed")
}

// wantLogged waits for text in b: a job's last lines can come after its end.
func wantLogged(t *testing.T, b *lockedBuffer, text string) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !strings.Contains(b.String(), text); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("log = %q, want %s", b.String(), text)
		}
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
		wantLogged(t, &logged, name)
	}
}
