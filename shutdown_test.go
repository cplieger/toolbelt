package toolbelt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestShutdown_IdleEngine: an engine with no work stops at once, refuses
// jobs afterwards, and a later call returns nil too.
func TestShutdown_IdleEngine(t *testing.T) {
	t.Parallel()
	e := newTestEngine(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := e.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown = %v, want nil", err)
	}
	if err := e.Shutdown(ctx); err != nil {
		t.Errorf("second Shutdown = %v, want nil", err)
	}
	if _, err := e.Update(); !errors.Is(err, ErrShuttingDown) {
		t.Errorf("Update after Shutdown = %v, want ErrShuttingDown", err)
	}
}

// pidFromFile waits for a stub to write its pid to path.
func pidFromFile(t *testing.T, path string) int {
	t.Helper()
	var pid int
	waitFor(t, "the stub's pid file", func() bool {
		b, err := os.ReadFile(path)
		if err != nil || !strings.HasSuffix(string(b), "\n") {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	})
	return pid
}

// TestShutdown_PastItsBoundKillsTheRunningJob: a job command that ignores
// SIGTERM holds Shutdown to its ctx, which then returns ctx.Err() only after
// the command's group has been sent SIGKILL; a later call waits for the same
// cleanup and returns nil once the job has ended. Not parallel: it watches
// sysKill.
func TestShutdown_PastItsBoundKillsTheRunningJob(t *testing.T) {
	var mu sync.Mutex
	var sent []sentSignal
	prev := sysKill
	sysKill = func(pid int, sig syscall.Signal) error {
		mu.Lock()
		sent = append(sent, sentSignal{pid, sig})
		mu.Unlock()
		return prev(pid, sig)
	}
	t.Cleanup(func() { sysKill = prev })

	e := newTestEngine(t, nil)
	pidFile := filepath.Join(t.TempDir(), "pid")
	jv, err := e.Add(t.Context(), &AddRequest{
		Name: "stubborn", Source: SourceManual, Version: "1",
		Install: fmt.Sprintf(`trap '' TERM; echo $$ > %q; sleep 600`, pidFile),
	})
	if err != nil {
		t.Fatal(err)
	}
	pid := pidFromFile(t, pidFile)

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if err := e.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v, want context.DeadlineExceeded", err)
	}
	mu.Lock()
	killed := slices.Contains(sent, sentSignal{-pid, syscall.SIGKILL})
	mu.Unlock()
	if !killed {
		t.Errorf("Shutdown returned before the job's group %d was sent SIGKILL", pid)
	}
	waitFor(t, "the job's command to die", func() bool { return procDead(pid) })

	later, cancelLater := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelLater()
	if err := e.Shutdown(later); err != nil {
		t.Errorf("later Shutdown = %v, want nil", err)
	}
	if v := waitJob(t, e, jv.ID); v.State != JobCancelled || v.CancelCause != CancelShutdown {
		t.Errorf("job = %s (%s), cause %q; want cancelled by shutdown", v.State, v.Error, v.CancelCause)
	}
}

// TestShutdown_CancelsAProbeInFlight: Shutdown ends the probe an Inventory
// call is running instead of waiting out probeTimeout, and the verdict is not
// cached.
func TestShutdown_CancelsAProbeInFlight(t *testing.T) {
	t.Parallel()
	e := newTestEngine(t, nil)
	pidFile := filepath.Join(t.TempDir(), "pid")
	writeStub(t, e, "tool", fmt.Sprintf(`echo $$ > %q; exec sleep 600`, pidFile))
	tool := Tool{Source: SourceManual, VersionArgs: []string{"--version"}}
	status := ToolStatus{InstalledVersion: "1.0.0", Bins: []string{"tool"}}
	verdict := make(chan probeVerdict, 1)
	go func() { verdict <- e.probeTool(context.Background(), "tool", &tool, &status) }()
	pid := pidFromFile(t, pidFile)

	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := e.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown = %v, want nil", err)
	}
	if d := time.Since(start); d >= probeTimeout/2 {
		t.Errorf("Shutdown took %v, as if it waited for the probe's %v timeout", d, probeTimeout)
	}
	v := <-verdict
	if v.OK || !strings.Contains(v.Reason, ErrShuttingDown.Error()) {
		t.Errorf("verdict = %+v, want no answer naming the shutdown", v)
	}
	e.probes.mu.Lock()
	cached := len(e.probes.entries)
	e.probes.mu.Unlock()
	if cached != 0 {
		t.Errorf("%d verdicts cached, want none", cached)
	}
	assertDead(t, pid)
}
