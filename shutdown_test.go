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
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/filesafe"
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

// returnsWithin reports whether errc yields within d, and what.
func returnsWithin(errc <-chan error, d time.Duration) (error, bool) {
	select {
	case err := <-errc:
		return err, true
	case <-time.After(d):
		return nil, false
	}
}

// TestShutdown_PastItsBoundKillsTheRunningJob: a job command that ignores
// SIGTERM holds Shutdown to its ctx. Past it, Shutdown returns ctx.Err() only
// once the command's group SIGKILL has been delivered, and a longer concurrent
// call returns nil only once the worker has finished the job. Not parallel: it
// replaces sysKill.
func TestShutdown_PastItsBoundKillsTheRunningJob(t *testing.T) {
	sent := recordSignals(t)
	var target atomic.Int64
	deliver := make(chan struct{})
	recorded := sysKill
	sysKill = func(pid int, sig syscall.Signal) error {
		if sig == syscall.SIGKILL && int64(pid) == -target.Load() {
			<-deliver
		}
		return recorded(pid, sig)
	}
	t.Cleanup(func() { sysKill = recorded })
	e := newTestEngine(t, nil)
	finalize, finalizing := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.queue.onChanged = func(j *Job) {
		if j.State == JobCancelled {
			once.Do(func() { close(finalizing) })
			<-finalize
		}
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	jv, err := e.Add(t.Context(), &AddRequest{
		Name: "stubborn", Source: SourceManual, Version: "1",
		Install: fmt.Sprintf(`trap '' TERM; echo $$ > %q; sleep 600`, pidFile),
	})
	if err != nil {
		t.Fatal(err)
	}
	pid := pidFromFile(t, pidFile)
	target.Store(int64(pid))

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	short, long := make(chan error, 1), make(chan error, 1)
	go func() { short <- e.Shutdown(ctx) }()
	go func() { long <- e.Shutdown(context.Background()) }()
	if err, ok := returnsWithin(short, time.Second); ok {
		t.Fatalf("Shutdown = %v past its bound before the group SIGKILL was delivered", err)
	}
	close(deliver)
	err, ok := returnsWithin(short, 5*time.Second)
	if !ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v (returned %v), want context.DeadlineExceeded", err, ok)
	}
	if !slices.Contains(sent(), sentSignal{-pid, syscall.SIGKILL}) {
		t.Errorf("Shutdown returned before the job's group %d was sent SIGKILL", pid)
	}
	<-finalizing
	if err, ok := returnsWithin(long, 300*time.Millisecond); ok {
		t.Fatalf("longer Shutdown = %v before the worker finished the job", err)
	}
	close(finalize)
	if err, ok := returnsWithin(long, 30*time.Second); !ok || err != nil {
		t.Errorf("longer Shutdown = %v (returned %v), want nil", err, ok)
	}
	if v := waitJob(t, e, jv.ID); v.State != JobCancelled || v.CancelCause != CancelShutdown {
		t.Errorf("job = %s (%s), cause %q; want cancelled by shutdown", v.State, v.Error, v.CancelCause)
	}
}

// TestShutdown_WaitsForAManifestWrite: a Shutdown that begins while an Add
// is writing tools.json returns only once that write has landed, so a second
// engine on the directory never has its edit renamed over; after it, every
// manifest change is refused with ErrShuttingDown and writes nothing. Not
// parallel: it replaces publishFile.
func TestShutdown_WaitsForAManifestWrite(t *testing.T) {
	e := newTestEngine(t, nil)
	writing, rename := make(chan struct{}), make(chan struct{})
	var once sync.Once
	write := publishFile
	publishFile = func(ctx context.Context, path string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
		if filepath.Base(path) == manifestFile && strings.Contains(string(data), "held") {
			once.Do(func() { close(writing) })
			<-rename
		}
		return write(ctx, path, data, opts...)
	}
	t.Cleanup(func() { publishFile = write })
	added := make(chan error, 1)
	go func() {
		_, err := e.Add(t.Context(), &AddRequest{Name: "held", Source: SourceManual, Version: "1", Install: "true"})
		added <- err
	}()
	<-writing
	stopped := make(chan error, 1)
	go func() { stopped <- e.Shutdown(context.Background()) }()
	if err, ok := returnsWithin(stopped, 300*time.Millisecond); ok {
		t.Fatalf("Shutdown = %v while the manifest write was pending", err)
	}
	close(rename)
	if err, ok := returnsWithin(stopped, 30*time.Second); !ok || err != nil {
		t.Fatalf("Shutdown = %v (returned %v), want nil", err, ok)
	}
	m, err := e.store.LoadManifest()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Tools["held"]; !ok {
		t.Error("Shutdown returned before the Add's manifest write landed")
	}
	if err := <-added; err != nil {
		t.Errorf("Add = %v, want its job cancelled by shutdown", err)
	}
	before, err := os.ReadFile(filepath.Join(e.configDir, manifestFile))
	if err != nil {
		t.Fatal(err)
	}
	f := true
	for name, call := range map[string]func() error{
		"Add": func() error {
			_, err := e.Add(t.Context(), &AddRequest{Name: "late", Source: SourceManual, Version: "1", Disabled: true})
			return err
		},
		"Patch":           func() error { _, err := e.Patch("held", PatchRequest{Disabled: &f}); return err },
		"Remove":          func() error { _, _, err := e.Remove("held"); return err },
		"ReplaceManifest": func() error { return e.ReplaceManifest([]byte(`{"version":2,"tools":{}}`), nil) },
		"SyncManifest":    func() error { _, err := e.SyncManifest(nil, SeenAbsent); return err },
		"EnsureInstalled": func() error { return e.EnsureInstalled(t.Context(), "held") },
	} {
		if err := call(); !errors.Is(err, ErrShuttingDown) {
			t.Errorf("%s after Shutdown = %v, want ErrShuttingDown", name, err)
		}
	}
	if after, _ := os.ReadFile(filepath.Join(e.configDir, manifestFile)); string(after) != string(before) {
		t.Errorf("tools.json changed after Shutdown:\n%s\nwant\n%s", after, before)
	}
}

// TestShutdown_CancelsAProbeInFlight: Shutdown ends the probe an Inventory
// call is running, an exec or an apt one, instead of waiting out
// probeTimeout; that Inventory returns ErrShuttingDown rather than a row that
// reads as not installed, and no verdict is cached. A probe ignoring SIGTERM
// is sent SIGKILL before Shutdown returns at its bound. Not parallel: it
// watches sysKill and stubs the apt binaries.
func TestShutdown_CancelsAProbeInFlight(t *testing.T) {
	cases := []struct {
		name   string
		source string        // an apt: source probes through a dpkg-query stub
		sleep  string        // the probed command, after it records its pid
		trap   bool          // the probed command ignores SIGTERM
		bound  time.Duration // Shutdown's ctx
		want   error         // Shutdown's result
	}{
		{name: "exec probe", source: SourceManual, sleep: "sleep", bound: 30 * time.Second},
		{name: "apt probe", source: "apt:jq", sleep: "/bin/sleep", bound: 30 * time.Second},
		{
			name: "probe ignoring SIGTERM past the bound", source: SourceManual, sleep: "sleep",
			trap: true, bound: 300 * time.Millisecond, want: context.DeadlineExceeded,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sent := recordSignals(t)
			pidFile := filepath.Join(t.TempDir(), "pid")
			// The trap is set before the pid is published, so Shutdown never
			// meets a stub that still dies on SIGTERM.
			body := fmt.Sprintf("echo $$ > %q; exec %s 600", pidFile, tc.sleep)
			if tc.trap {
				body = "trap '' TERM; " + body
			}
			tool := Tool{Source: tc.source}
			var e *Engine
			if tc.source == SourceManual {
				e = newTestEngine(t, nil)
				writeStub(t, e, "tool", body)
				tool.Version, tool.VersionArgs = "1.0.0", []string{"--version"}
			} else {
				s := stubApt(t)
				fakeRoot(t)
				e = newTestEngine(t, nil)
				if err := os.WriteFile(filepath.Join(s.dir, "dpkg-query"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
					t.Fatalf("Setup: %v", err)
				}
			}
			if err := e.store.MutateManifest(func(m *Manifest) error { m.Tools["tool"] = tool; return nil }); err != nil {
				t.Fatalf("Setup: %v", err)
			}
			if err := e.store.setToolStatus("tool", func(s *ToolStatus) {
				s.InstalledVersion, s.Bins = "1.0.0", []string{"tool"}
			}); err != nil {
				t.Fatalf("Setup: %v", err)
			}
			inventory := make(chan error, 1)
			go func() { _, err := e.Inventory(); inventory <- err }()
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
			if err := <-inventory; !errors.Is(err, ErrShuttingDown) {
				t.Errorf("Inventory = %v, want ErrShuttingDown", err)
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

// hookStoreOpen routes every store file open of e through hook.
func hookStoreOpen(e *Engine, hook func(path string)) {
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	e.store.open = func(path string) (*os.File, error) {
		hook(path)
		return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	}
}

// TestShutdown_RefusesReadsAtEntry: once Shutdown has begun, a call that
// reads the store refuses before its first read, so a call made during a
// consumer's own stop never waits on a stalled volume. A search still
// answers from the catalog, unfiltered as when tools.json cannot be read.
func TestShutdown_RefusesReadsAtEntry(t *testing.T) {
	t.Parallel()
	e := newSearchEngine(t, probeCatalog(1, 0, false), "zqx-01")
	shutdownForTest(t, e)
	var opened atomic.Int32
	hookStoreOpen(e, func(string) { opened.Add(1) })
	for name, call := range map[string]func() error{
		"Inventory":          func() error { _, err := e.Inventory(); return err },
		"Install":            func() error { _, err := e.Install("zqx-01"); return err },
		"Reconcile":          func() error { _, _, err := e.Reconcile(ReconcileMissing); return err },
		"ReconcileAndUpdate": func() error { _, _, err := e.ReconcileAndUpdate(); return err },
		"Add":                func() error { _, err := e.Add(t.Context(), &AddRequest{Name: "zqx-01"}); return err },
	} {
		if err := call(); !errors.Is(err, ErrShuttingDown) {
			t.Errorf("%s after Shutdown = %v, want ErrShuttingDown", name, err)
		}
		if n := opened.Swap(0); n != 0 {
			t.Errorf("%s after Shutdown opened %d store files, want none", name, n)
		}
	}
	if got := entryNames(e.SearchWithCounts("zqx").Installable); !slices.Equal(got, []string{"zqx-01"}) {
		t.Errorf("SearchWithCounts after Shutdown found %v, want the unfiltered [zqx-01]", got)
	}
	if n := opened.Load(); n != 0 {
		t.Errorf("SearchWithCounts after Shutdown opened %d store files, want none", n)
	}
}

// TestShutdown_WaitsForAReadInFlight: a Shutdown that begins while a call
// reads the store returns only once that call is done, so a consumer that
// joins its own readers after Shutdown returns nil waits for nothing more.
func TestShutdown_WaitsForAReadInFlight(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		file string // the store file whose first open blocks
		call func(e *Engine) error
		want error
	}{
		{name: "Inventory", file: manifestFile, want: ErrShuttingDown,
			call: func(e *Engine) error { _, err := e.Inventory(); return err }},
		{name: "Install", file: manifestFile, want: ErrShuttingDown,
			call: func(e *Engine) error { _, err := e.Install("zqx-01"); return err }},
		{name: "Reconcile", file: stateFile, want: ErrShuttingDown,
			call: func(e *Engine) error { _, _, err := e.Reconcile(ReconcileMissing); return err }},
		{name: "Add", file: manifestFile, want: ErrShuttingDown,
			call: func(e *Engine) error {
				_, err := e.Add(context.Background(), &AddRequest{Name: "zqx-02", Source: SourceManual, Version: "1", Install: "true"})
				return err
			}},
		{name: "EnsureInstalled", file: stateFile, want: ErrShuttingDown,
			call: func(e *Engine) error { return e.EnsureInstalled(context.Background(), "zqx-01") }},
		{name: "SearchWithCounts", file: manifestFile,
			call: func(e *Engine) error { e.SearchWithCounts("zqx"); return nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newSearchEngine(t, probeCatalog(2, 0, false), "zqx-01")
			reading, release := make(chan struct{}), make(chan struct{})
			var blocked, released sync.Once
			t.Cleanup(func() { released.Do(func() { close(release) }) })
			hookStoreOpen(e, func(path string) {
				if filepath.Base(path) == tc.file {
					blocked.Do(func() { close(reading); <-release })
				}
			})
			returned := make(chan error, 1)
			go func() { returned <- tc.call(e) }()
			<-reading
			stopped := make(chan error, 1)
			go func() { stopped <- e.Shutdown(context.Background()) }()
			if err, ok := returnsWithin(stopped, 300*time.Millisecond); ok {
				t.Fatalf("Shutdown = %v while %s was reading %s", err, tc.name, tc.file)
			}
			released.Do(func() { close(release) })
			if err, ok := returnsWithin(stopped, 30*time.Second); !ok || err != nil {
				t.Fatalf("Shutdown = %v (returned %v), want nil", err, ok)
			}
			if err := <-returned; !errors.Is(err, tc.want) {
				t.Errorf("%s = %v, want %v", tc.name, err, tc.want)
			}
		})
	}
}
