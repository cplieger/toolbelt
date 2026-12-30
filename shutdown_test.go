package toolbelt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/core/filesafe"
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

// within returns what ch yields, failing t when nothing comes within 30s.
func within[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(30 * time.Second):
		t.Fatalf("no %s within 30s", what)
		var zero T
		return zero
	}
}

// newEngineWithTool is newTestEngine with one enabled manual entry, "tool",
// and a package index. A search for "zqx" finds two installable and two
// uninstallable catalog entries, of which the manifest holds zqx-01 and
// zqx-u01, disabled.
func newEngineWithTool(t *testing.T) *Engine {
	t.Helper()
	e := newTestEngine(t, probeCatalog(2, 2, false))
	e.aptIdx = newAptIndex(slog.Default())
	if err := e.store.MutateManifest(func(m *Manifest) error {
		m.Tools["tool"] = Tool{Source: SourceManual, Version: "1", Install: "true"}
		m.Tools["zqx-01"] = Tool{Source: "npm:zqx-01", Version: "1.0.0", Disabled: true}
		m.Tools["zqx-u01"] = Tool{Source: "npm:zqx-u01", Version: "1.0.0", Disabled: true}
		return nil
	}); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	return e
}

// holdFirstOpen holds the first open of file in e's store until release is
// called, and closes reading when that open begins. A cleanup releases it and
// waits for finished, so the held call is done before t's directories go.
func holdFirstOpen(t *testing.T, e *Engine, file string, finished <-chan struct{}) (reading <-chan struct{}, release func()) {
	t.Helper()
	began, gate := make(chan struct{}), make(chan struct{})
	var blocked, released sync.Once
	release = func() { released.Do(func() { close(gate) }) }
	e.store.mu.Lock()
	e.store.open = func(path string) (*os.File, error) {
		if filepath.Base(path) == file {
			blocked.Do(func() { close(began); <-gate })
		}
		return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	}
	e.store.mu.Unlock()
	t.Cleanup(func() {
		release()
		select {
		case <-finished:
		case <-time.After(30 * time.Second):
			t.Error("the held call did not return within 30s of its release")
		}
	})
	return began, release
}

// TestShutdown_RefusesReadsOnceBegun: from the moment Shutdown begins, while
// it still waits for an Inventory that holds the store in a read, Inventory
// and every call that starts a job refuse before their first store read, so
// a call made during a consumer's own stop never waits on a stalled volume.
func TestShutdown_RefusesReadsOnceBegun(t *testing.T) {
	t.Parallel()
	e := newEngineWithTool(t)
	held, finished := make(chan error, 1), make(chan struct{})
	reading, release := holdFirstOpen(t, e, manifestFile, finished)
	go func() {
		defer close(finished)
		_, err := e.Inventory()
		held <- err
	}()
	within(t, "first read of the held Inventory", reading)
	stopped := make(chan error, 1)
	go func() { stopped <- e.Shutdown(context.Background()) }()
	within(t, "end of the engine's life", e.life.Done())
	for name, call := range map[string]func() error{
		"Inventory":          func() error { _, err := e.Inventory(); return err },
		"Install":            func() error { _, err := e.Install("tool"); return err },
		"Reconcile":          func() error { _, _, err := e.Reconcile(ReconcileMissing); return err },
		"ReconcileAndUpdate": func() error { _, _, err := e.ReconcileAndUpdate(); return err },
		"Add":                func() error { _, err := e.Add(t.Context(), &AddRequest{Name: "tool"}); return err },
		"EnsureInstalled":    func() error { return e.EnsureInstalled(t.Context(), "tool") },
		"SearchWithCounts": func() error {
			sc, err := e.SearchWithCounts("zqx")
			if !reflect.ValueOf(sc).IsZero() {
				return fmt.Errorf("a result with the refusal: %+v", sc)
			}
			return err
		},
	} {
		// A call that reads the store waits on the held read.
		res := make(chan error, 1)
		go func() { res <- call() }()
		err, ok := returnsWithin(res, 5*time.Second)
		if !ok {
			t.Errorf("%s once Shutdown began waited on the store", name)
			continue
		}
		if !errors.Is(err, ErrShuttingDown) {
			t.Errorf("%s once Shutdown began = %v, want ErrShuttingDown", name, err)
		}
	}
	select {
	case err := <-stopped:
		t.Fatalf("Shutdown = %v while an Inventory was reading", err)
	default:
	}
	release()
	if err := within(t, "return of Shutdown", stopped); err != nil {
		t.Fatalf("Shutdown = %v, want nil", err)
	}
	if err := within(t, "return of the held Inventory", held); !errors.Is(err, ErrShuttingDown) {
		t.Errorf("Inventory under way at Shutdown = %v, want ErrShuttingDown", err)
	}
}

// TestShutdown_WaitsForAReadInFlight: a Shutdown that begins while a call
// reads the store for a job returns only once that call is done, so a
// consumer that joins its own callers after Shutdown returns nil waits for
// nothing more.
func TestShutdown_WaitsForAReadInFlight(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		file string // the store file whose first open is held
		call func(e *Engine) error
		want error
	}{
		{
			name: "Install", file: manifestFile, want: ErrShuttingDown,
			call: func(e *Engine) error { _, err := e.Install("tool"); return err },
		},
		{
			name: "Reconcile", file: stateFile, want: ErrShuttingDown,
			call: func(e *Engine) error { _, _, err := e.Reconcile(ReconcileMissing); return err },
		},
		{
			name: "Add", file: manifestFile, want: ErrShuttingDown,
			call: func(e *Engine) error {
				_, err := e.Add(context.Background(), &AddRequest{Name: "other", Source: SourceManual, Version: "1", Install: "true"})
				return err
			},
		},
		{
			// Its first state read comes after hydration, which reads only the manifest.
			name: "EnsureInstalled", file: stateFile, want: ErrShuttingDown,
			call: func(e *Engine) error { return e.EnsureInstalled(context.Background(), "tool") },
		},
		{
			// A search under way finishes with its filter and returns its result.
			name: "SearchWithCounts", file: manifestFile,
			call: func(e *Engine) error {
				sc, err := e.SearchWithCounts("zqx")
				if err != nil {
					return err
				}
				if got := entryNames(sc.Installable); !slices.Equal(got, []string{"zqx-02"}) || sc.InstallableMatched != 1 {
					return fmt.Errorf("Installable = %q (%d matched), want zqx-02 alone", got, sc.InstallableMatched)
				}
				if got := entryNames(sc.Unavailable); !slices.Equal(got, []string{"zqx-u02"}) || sc.UnavailableMatched != 1 {
					return fmt.Errorf("Unavailable = %q (%d matched), want zqx-u02 alone", got, sc.UnavailableMatched)
				}
				return nil
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEngineWithTool(t)
			returned, finished := make(chan error, 1), make(chan struct{})
			reading, release := holdFirstOpen(t, e, tc.file, finished)
			go func() {
				defer close(finished)
				returned <- tc.call(e)
			}()
			within(t, "held read", reading)
			stopped := make(chan error, 1)
			go func() { stopped <- e.Shutdown(context.Background()) }()
			if err, ok := returnsWithin(stopped, 300*time.Millisecond); ok {
				t.Fatalf("Shutdown = %v while %s was reading %s", err, tc.name, tc.file)
			}
			release()
			if err := within(t, "return of Shutdown", stopped); err != nil {
				t.Fatalf("Shutdown = %v, want nil", err)
			}
			if err := within(t, "return of "+tc.name, returned); !errors.Is(err, tc.want) {
				t.Errorf("%s = %v, want %v", tc.name, err, tc.want)
			}
		})
	}
}

// TestShutdown_ClosesTheGateWithTheQueueStop: the cancel view the stopping
// worker delivers finds Inventory and SearchWithCounts refused, even while
// Shutdown is still stopping the engine. Holding the apt index's lock stops
// Shutdown between the queue's stop and the end of the engine's life.
func TestShutdown_ClosesTheGateWithTheQueueStop(t *testing.T) {
	t.Parallel()
	e := newSearchEngine(t, nil)
	inventory, search := make(chan error, 1), make(chan error, 1)
	var once sync.Once
	e.queue.onChanged = func(j *Job) {
		if j.State == JobCancelled {
			once.Do(func() {
				_, err := e.Inventory()
				inventory <- err
				_, err = e.SearchWithCounts("")
				search <- err
			})
		}
	}
	if _, err := e.Add(t.Context(), &AddRequest{Name: "slow", Source: SourceManual, Version: "1", Install: "sleep 600"}); err != nil {
		t.Fatal(err)
	}
	e.aptIdx.mu.Lock()
	stopped := make(chan error, 1)
	go func() { stopped <- e.Shutdown(context.Background()) }()
	err, ok := returnsWithin(inventory, 300*time.Millisecond)
	e.aptIdx.mu.Unlock()
	if !ok {
		err = within(t, "Inventory of the cancel callback", inventory)
	}
	if !errors.Is(err, ErrShuttingDown) {
		t.Errorf("Inventory from the cancel callback = %v, want ErrShuttingDown", err)
	}
	if err := within(t, "search of the cancel callback", search); !errors.Is(err, ErrShuttingDown) {
		t.Errorf("SearchWithCounts from the cancel callback = %v, want ErrShuttingDown", err)
	}
	if err := within(t, "return of Shutdown", stopped); err != nil {
		t.Errorf("Shutdown = %v, want nil", err)
	}
}

// callOnLog runs for each record on the goroutine that logs it, as an app's
// synchronous log handler does.
type callOnLog func(slog.Record)

func (callOnLog) Enabled(context.Context, slog.Level) bool { return true }
func (h callOnLog) WithAttrs([]slog.Attr) slog.Handler     { return h }
func (h callOnLog) WithGroup(string) slog.Handler          { return h }

func (h callOnLog) Handle(_ context.Context, r slog.Record) error {
	h(r)
	return nil
}

// TestShutdown_ALogHandlerMayCallTheEngine: a log handler that calls Inventory
// when the apt index records a parsed list or a failed refresh, while a
// Shutdown begins, gets ErrShuttingDown at once: the index logs holding no
// lock Shutdown takes. Not parallel: the ensure case stubs apt.
func TestShutdown_ALogHandlerMayCallTheEngine(t *testing.T) {
	const loaded, failed = "toolbelt: apt package index loaded", "toolbelt: apt package index refresh failed"
	cases := map[string]struct {
		message string
		load    func(t *testing.T, a *aptIndex)
	}{
		"refresh": {loaded, func(_ *testing.T, a *aptIndex) {
			a.finishRefresh(map[string]string{"jq": "JSON processor"}, nil, true)
		}},
		"failed refresh": {failed, func(_ *testing.T, a *aptIndex) {
			a.finishRefresh(nil, errors.New("apt-get update failed"), true)
		}},
		"ensure": {loaded, func(t *testing.T, a *aptIndex) {
			s := stubApt(t)
			dump := "#!/bin/sh\nprintf 'Package: jq\\nDescription: JSON processor\\n\\n'\n"
			if err := os.WriteFile(filepath.Join(s.dir, "apt-cache"), []byte(dump), 0o755); err != nil {
				t.Fatalf("Setup: %v", err)
			}
			fakeAptHost(t, 0)
			if err := a.ensure(t.Context()); err != nil {
				t.Fatalf("ensure: %v", err)
			}
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newTestEngine(t, nil)
			stopped, inventory := make(chan error, 1), make(chan error, 1)
			var got error
			var answered, logged bool
			e.aptIdx = newAptIndex(slog.New(callOnLog(func(r slog.Record) {
				if logged || r.Message != tc.message {
					return
				}
				logged = true
				go func() { stopped <- e.Shutdown(t.Context()) }()
				waitFor(t, "Shutdown to begin", func() bool {
					if e.shuttingDown() || !e.lifeMu.TryLock() {
						return true
					}
					e.lifeMu.Unlock()
					return false
				})
				go func() { _, err := e.Inventory(); inventory <- err }()
				got, answered = returnsWithin(inventory, 30*time.Second)
			})))
			tc.load(t, e.aptIdx)
			if !logged {
				t.Fatalf("the apt index logged no %q", tc.message)
			}
			if !answered {
				t.Error("Inventory from the log handler still waited on Shutdown after 30s")
				got = within(t, "return of the handler's Inventory", inventory)
			}
			if !errors.Is(got, ErrShuttingDown) {
				t.Errorf("Inventory from the log handler = %v, want ErrShuttingDown", got)
			}
			if err := within(t, "return of Shutdown", stopped); err != nil {
				t.Errorf("Shutdown = %v, want nil", err)
			}
		})
	}
}
