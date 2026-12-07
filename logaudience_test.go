package toolbelt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// rawHandler keeps every string a record hands it, unescaped, as a custom
// handler would see it.
type rawHandler struct {
	mu   *sync.Mutex
	seen *[]string
}

func (rawHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h rawHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	*h.seen = append(*h.seen, r.Message)
	r.Attrs(func(a slog.Attr) bool {
		*h.seen = append(*h.seen, a.Key+"="+fmt.Sprint(a.Value.Resolve().Any()))
		return true
	})
	return nil
}

func (h rawHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h rawHandler) WithGroup(string) slog.Handler      { return h }

func (h rawHandler) strings() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), *h.seen...)
}

// TestChildFailureTailNeverReachesTheLogger pins that a failed install's
// output stays in the job transcript and the stored status, while the process
// logger gets only the operation, the exit status and the failure class.
func TestChildFailureTailNeverReachesTheLogger(t *testing.T) {
	dir := t.TempDir()
	logs := rawHandler{mu: &sync.Mutex{}, seen: &[]string{}}
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(logs)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })

	job, err := e.Add(t.Context(), &AddRequest{
		Name: "leaky", Source: SourceManual, Version: "1.0.0",
		Install: `echo TOKEN=TAILMARK; exit 3`,
	})
	if err != nil {
		t.Fatal(err)
	}
	final := waitJob(t, e, job.ID)
	if final.State != JobFailed {
		t.Fatalf("job state = %s, want failed", final.State)
	}
	if !strings.Contains(final.Error, "TAILMARK") {
		t.Errorf("job error = %q, want the failure tail", final.Error)
	}
	if got := mustState(t, e.store).Tools["leaky"].LastError; !strings.Contains(got, "TAILMARK") {
		t.Errorf("stored last_error = %q, want the failure tail", got)
	}
	if !strings.Contains(strings.Join(final.OutputTail, "\n"), "TAILMARK") {
		t.Errorf("job output = %q, want the transcript", final.OutputTail)
	}
	logged := strings.Join(logs.strings(), "\n")
	if strings.Contains(logged, "TAILMARK") {
		t.Errorf("logger received the child's output:\n%s", logged)
	}
	if !strings.Contains(logged, "exit_status=3") || !strings.Contains(logged, "class=exited non-zero") {
		t.Errorf("logger lacks the exit status and class:\n%s", logged)
	}
}

// TestAptIndexLogsNoCommandOutput pins that the apt index's background
// failures log the operation and exit status, never what apt printed.
func TestAptIndexLogsNoCommandOutput(t *testing.T) {
	exitErr := exec.Command("sh", "-c", "exit 100").Run()
	if _, ok := errors.AsType[*exec.ExitError](exitErr); !ok {
		t.Fatalf("sh exit = %v, want an *exec.ExitError", exitErr)
	}
	logs := rawHandler{mu: &sync.Mutex{}, seen: &[]string{}}
	a := newAptIndex(slog.New(logs))
	cause := commandFailed("apt-get update", exitErr, "E: https://user:SECRETMARK@mirror.invalid/ failed")
	a.finishRefresh(nil, fmt.Errorf("wrapped: %w", cause), true)

	logged := strings.Join(logs.strings(), "\n")
	if strings.Contains(logged, "SECRETMARK") || strings.Contains(logged, "mirror.invalid") {
		t.Errorf("logger received apt's output:\n%s", logged)
	}
	if !strings.Contains(logged, "operation=apt-get update") || !strings.Contains(logged, "exit_status=100") {
		t.Errorf("logger lacks the operation and exit status:\n%s", logged)
	}
	if !strings.Contains(cause.Error(), "SECRETMARK") {
		t.Errorf("error text = %q, want the captured output for its stored readers", cause)
	}
	if !errors.Is(cause, exitErr) {
		t.Errorf("errors.Is(%v, exit error) = false, want the cause kept", cause)
	}
}

// TestProbeOutputNeverReachesTheLogger pins that a probe verdict quoting the
// binary's own output keeps that text out of the process logger.
func TestProbeOutputNeverReachesTheLogger(t *testing.T) {
	dir := t.TempDir()
	logs := rawHandler{mu: &sync.Mutex{}, seen: &[]string{}}
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(logs)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	for name, script := range map[string]string{
		"version mismatch": "#!/bin/sh\necho TOKEN=PROBEMARK\n",
		"cannot execute":   "#!/bin/sh\necho TOKEN=PROBEMARK >&2\nexit 127\n",
	} {
		t.Run(name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "tool")
			writeExecutable(t, target, script)
			v := e.runProbe(t.Context(), target, []string{"--version"}, "9.9.9", true)
			if v.OK || !strings.Contains(v.Reason, "PROBEMARK") {
				t.Fatalf("verdict = %+v, want a failure whose reason quotes the output", v)
			}
			e.logVerdict("tool", v)
			if logged := strings.Join(logs.strings(), "\n"); strings.Contains(logged, "PROBEMARK") {
				t.Errorf("logger received the probe's output:\n%s", logged)
			}
		})
	}
}

// TestInstallCheckFailureOutputNeverReachesTheLogger pins that an install
// whose check fails keeps the probed binary's output in the job error and the
// stored status, while the job-failed log line gets only the operation and a
// fixed class.
func TestInstallCheckFailureOutputNeverReachesTheLogger(t *testing.T) {
	for _, tc := range []struct {
		name, script, class string
	}{
		{name: "cannot execute", script: `echo TOKEN=VERIFYMARK >&2; exit 127`, class: "exit_status=127 class=exited non-zero"},
		{name: "version mismatch", script: `echo TOKEN=VERIFYMARK`, class: "class=reported another version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			logs := rawHandler{mu: &sync.Mutex{}, seen: &[]string{}}
			e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(logs)})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { shutdownForTest(t, e) })
			job, err := e.Add(t.Context(), &AddRequest{
				Name: "leaky", Source: SourceManual, Version: "1.0.0", VersionArgs: []string{"--version"},
				Install: `printf '#!/bin/sh\n` + tc.script + `\n' > "$BIN/leaky"; chmod +x "$BIN/leaky"`,
			})
			if err != nil {
				t.Fatal(err)
			}
			final := waitJob(t, e, job.ID)
			if final.State != JobFailed || !strings.Contains(final.Error, "VERIFYMARK") {
				t.Fatalf("job = %s (%q), want failed with the probe's output", final.State, final.Error)
			}
			if got := mustState(t, e.store).Tools["leaky"].LastError; !strings.Contains(got, "VERIFYMARK") {
				t.Errorf("stored last_error = %q, want the probe's output", got)
			}
			logged := strings.Join(logs.strings(), "\n")
			if strings.Contains(logged, "VERIFYMARK") {
				t.Errorf("logger received the probe's output:\n%s", logged)
			}
			if !strings.Contains(logged, "operation=install check "+tc.class) {
				t.Errorf("logger lacks the operation and class %q:\n%s", tc.class, logged)
			}
		})
	}
}

// TestInstallCheckStartFailureLogsTheError pins that a probe which cannot
// start, and so quotes no output, logs its own error text.
func TestInstallCheckStartFailureLogsTheError(t *testing.T) {
	dir := t.TempDir()
	logs := rawHandler{mu: &sync.Mutex{}, seen: &[]string{}}
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(logs)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	job, err := e.Add(t.Context(), &AddRequest{
		Name: "nostart", Source: SourceManual, Version: "1.0.0", VersionArgs: []string{"--version"},
		Install: `printf '#!/nonexistent/interpreter\n' > "$BIN/nostart"; chmod +x "$BIN/nostart"`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, job.ID); final.State != JobFailed || !strings.Contains(final.Error, "cannot execute") {
		t.Fatalf("job = %s (%q), want failed on the start error", final.State, final.Error)
	}
	logged := strings.Join(logs.strings(), "\n")
	if !strings.Contains(logged, "reason=cannot execute") || strings.Contains(logged, "class=did not complete") {
		t.Errorf("logger got %q, want the start error's own text", logged)
	}
}

// TestAptInstallCheckFailureLogsNoCommandOutput pins the same for an apt
// row whose dpkg-query read fails or answers a record it cannot read.
func TestAptInstallCheckFailureLogsNoCommandOutput(t *testing.T) {
	for _, tc := range []struct {
		name, mark, logged string
		setup              func(*testing.T, *aptStub)
	}{
		{
			name: "query fails", mark: "parsing file", logged: "operation=install check exit_status=2",
			setup: func(t *testing.T, s *aptStub) { s.failQueriesAfter(t, 0) },
		},
		{
			name: "unreadable record", mark: "DPKGMARK", logged: "operation=install check class=unreadable status",
			setup: func(t *testing.T, s *aptStub) { s.setInstalled(t, "1.6-1\tTOKEN=DPKGMARK") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeRoot(t)
			s := stubApt(t)
			e := newTestEngine(t, nil)
			setAptRow(t, e, false, true)
			tc.setup(t, s)
			m, err := e.store.LoadManifest()
			if err != nil {
				t.Fatal(err)
			}
			tool := m.Tools["jq"]
			err = e.verifyInstalled(t.Context(), "jq", &tool, func(string) {})
			if err == nil || !strings.Contains(err.Error(), tc.mark) {
				t.Fatalf("verifyInstalled = %v, want dpkg-query's answer in the error text", err)
			}
			logs := rawHandler{mu: &sync.Mutex{}, seen: &[]string{}}
			slog.New(logs).Warn("toolbelt: job failed", "error", loggedError(err))
			logged := strings.Join(logs.strings(), "\n")
			if strings.Contains(logged, tc.mark) || !strings.Contains(logged, tc.logged) {
				t.Errorf("logger got %q, want %q only", logged, tc.logged)
			}
		})
	}
}

// writeExecutable writes an executable script under ForkLock, so a parallel
// fork cannot hold it open for writing when it runs (golang/go#22315).
func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}
