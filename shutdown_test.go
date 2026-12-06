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
// SIGTERM holds Shutdown to its ctx, which then returns ctx.Err() at once, only
// after the command's group has been sent SIGKILL; a later call waits for the
// same cleanup and returns nil once the job has ended. Not parallel: it
// watches sysKill.
func TestShutdown_PastItsBoundKillsTheRunningJob(t *testing.T) {
	sent := recordSignals(t)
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

	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if err := e.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Shutdown took %v past a 300ms bound", d)
	}
	if !slices.Contains(sent(), sentSignal{-pid, syscall.SIGKILL}) {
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
// call is running, an exec or an apt one, instead of waiting out
// probeTimeout, and the verdict names the shutdown and is not cached. A probe
// ignoring SIGTERM is sent SIGKILL before Shutdown returns at its bound. Not
// parallel: it watches sysKill and stubs the apt binaries.
func TestShutdown_CancelsAProbeInFlight(t *testing.T) {
	cases := []struct {
		name   string
		source string        // an apt: source probes through a dpkg-query stub
		script string        // the probed command, after it records its pid
		bound  time.Duration // Shutdown's ctx
		want   error         // Shutdown's result
	}{
		{name: "exec probe", source: SourceManual, script: "exec sleep 600", bound: 30 * time.Second},
		{name: "apt probe", source: "apt:jq", script: "exec /bin/sleep 600", bound: 30 * time.Second},
		{
			name: "probe ignoring SIGTERM past the bound", source: SourceManual,
			script: "trap '' TERM; exec sleep 600", bound: 300 * time.Millisecond, want: context.DeadlineExceeded,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sent := recordSignals(t)
			pidFile := filepath.Join(t.TempDir(), "pid")
			body := fmt.Sprintf("echo $$ > %q; %s", pidFile, tc.script)
			tool := Tool{Source: tc.source}
			var status ToolStatus
			var e *Engine
			if tc.source == SourceManual {
				e = newTestEngine(t, nil)
				writeStub(t, e, "tool", body)
				tool.VersionArgs = []string{"--version"}
				status = ToolStatus{InstalledVersion: "1.0.0", Bins: []string{"tool"}}
			} else {
				s := stubApt(t)
				fakeRoot(t)
				e = newTestEngine(t, nil)
				if err := os.WriteFile(filepath.Join(s.dir, "dpkg-query"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
					t.Fatalf("Setup: %v", err)
				}
			}
			verdict := make(chan probeVerdict, 1)
			go func() { verdict <- e.probeTool(context.Background(), "tool", &tool, &status) }()
			pid := pidFromFile(t, pidFile)

			start := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), tc.bound)
			defer cancel()
			if err := e.Shutdown(ctx); !errors.Is(err, tc.want) {
				t.Fatalf("Shutdown = %v, want %v", err, tc.want)
			}
			if d := time.Since(start); d >= probeTimeout/2 {
				t.Errorf("Shutdown took %v, as if it waited for the probe's %v timeout", d, probeTimeout)
			}
			if tc.want != nil && !slices.Contains(sent(), sentSignal{-pid, syscall.SIGKILL}) {
				t.Errorf("Shutdown returned before the probe's group %d was sent SIGKILL", pid)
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
		})
	}
}
