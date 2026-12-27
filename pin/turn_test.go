package pin

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// serialLog is a log handler that calls fn with each record while it holds
// its own mutex, as slog's own handlers hold theirs while they write.
type serialLog struct {
	mu *sync.Mutex
	fn func(r slog.Record)
}

func newSerialLog(fn func(r slog.Record)) *slog.Logger {
	return slog.New(serialLog{mu: &sync.Mutex{}, fn: fn})
}

func (serialLog) Enabled(context.Context, slog.Level) bool { return true }

func (s serialLog) Handle(_ context.Context, r slog.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fn(r)
	return nil
}

func (s serialLog) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s serialLog) WithGroup(string) slog.Handler      { return s }

// rescanResult is what a Rescan run from app code answered, and whether it
// answered within its window.
type rescanResult struct {
	err      error
	answered bool
	ok       bool
}

// rescanWithin calls m.Rescan from another goroutine and waits up to d for
// its answer. On a timeout it cancels the call and returns, so the handler
// calling it can unwind, and the test's cleanup waits up to d for the call.
func rescanWithin(t *testing.T, m *Manager, d time.Duration) rescanResult {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan rescanResult, 1)
	go func() {
		ok, err := m.Rescan(ctx)
		done <- rescanResult{ok: ok, err: err, answered: true}
	}()
	select {
	case r := <-done:
		cancel()
		return r
	case <-time.After(d):
		cancel()
		t.Cleanup(func() {
			select {
			case <-done:
			case <-time.After(d):
				t.Error("the timed-out Rescan had not ended by the test's end")
			}
		})
		return rescanResult{}
	}
}

// wantActivated fails t unless r is a Rescan that answered and activated a
// version.
func wantActivated(t *testing.T, who string, r rescanResult) {
	t.Helper()
	switch {
	case !r.answered:
		t.Errorf("Rescan from the %s did not answer within 10s", who)
	case !r.ok || r.err != nil:
		t.Errorf("Rescan from the %s = %v, %v, want a version activated", who, r.ok, r.err)
	}
}

// TestALogHandlerMayCallRescan: a log handler that holds its own mutex and
// calls Rescan when a line logged in the operation slot reaches it gets its
// answer at once, for a line of Ensure's first pass, of its second pass and
// of a Rescan: each reaches the logger once the slot is free, and the nested
// Rescan's own lines wait behind the one being handled.
func TestALogHandlerMayCallRescan(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		byRescan      bool
	}{
		{"Ensure's first pass", "installing", false},
		{"Ensure's second pass", "installed", false},
		{"a Rescan", "version active", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newFakeEnv(t)
			env.placeVersion(prevVersion)
			var armed, fired atomic.Bool
			results := make(chan rescanResult, 1)
			var m *Manager
			m = env.manager(func(c *Config) {
				c.Logger = newSerialLog(func(r slog.Record) {
					if armed.Load() && r.Message == tc.message && fired.CompareAndSwap(false, true) {
						results <- rescanWithin(t, m, 10*time.Second)
					}
				})
			})
			armed.Store(!tc.byRescan)
			if err := m.Ensure(t.Context()); err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			if tc.byRescan {
				armed.Store(true)
				if ok, err := m.Rescan(t.Context()); !ok || err != nil {
					t.Fatalf("Rescan = %v, %v", ok, err)
				}
			}
			select {
			case r := <-results:
				wantActivated(t, "log handler", r)
			default:
				t.Fatalf("no line %q reached the log handler", tc.message)
			}
		})
	}
}

// TestAProxyFuncMayCallRescan: a Config.Proxy that calls Rescan gets its
// answer at once, because the download that asks it runs outside the
// operation slot.
func TestAProxyFuncMayCallRescan(t *testing.T) {
	resolveTo(t, publicAddr)
	env := newFakeEnv(t)
	env.placeVersion(prevVersion)
	var fired atomic.Bool
	results := make(chan rescanResult, 1)
	var m *Manager
	m, err := New(env.config(func(c *Config) {
		c.Proxy = func(*http.Request) (*url.URL, error) {
			if fired.CompareAndSwap(false, true) {
				results <- rescanWithin(t, m, 10*time.Second)
			}
			return nil, errors.New("no proxy")
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	fetch := m.fetch
	env.wire(m)
	m.fetch = fetch
	if err := m.Ensure(t.Context()); err == nil {
		t.Fatal("Ensure through a refusing proxy function succeeded")
	}
	select {
	case r := <-results:
		wantActivated(t, "proxy function", r)
	default:
		t.Fatal("the download never asked the proxy function")
	}
}

// TestEnsureInstallsNoDownloadThePinNoLongerNeeds: when another Ensure
// installs the pin while one downloads, the second pass of the one that
// downloaded selects the installed pin and installs nothing. The other Ensure
// runs from inside the download, which holds no slot.
func TestEnsureInstallsNoDownloadThePinNoLongerNeeds(t *testing.T) {
	env := newFakeEnv(t)
	logs := &logRecorder{}
	m := env.manager(func(c *Config) { c.Logger = slog.New(logs) })
	var nested atomic.Bool
	env.onFetch = func(dst io.Writer) error {
		if nested.CompareAndSwap(false, true) {
			inner := make(chan error, 1)
			go func() { inner <- m.Ensure(t.Context()) }()
			select {
			case err := <-inner:
				if err != nil {
					t.Errorf("the Ensure run during the download = %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Error("an Ensure run during the download still waited on the operation slot after 10s")
			}
		}
		_, err := dst.Write(env.archive)
		return err
	}
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	installs := 0
	for _, msg := range logs.messages(slog.LevelInfo) {
		if msg == "installed" {
			installs++
		}
	}
	if env.fetchCount() != 2 || installs != 1 || m.Version() != pinnedVersion {
		t.Errorf("fetches = %d, installs = %d, Version() = %q, want two downloads, one install, the pin served",
			env.fetchCount(), installs, m.Version())
	}
	if got := logs.messages(slog.LevelWarn); slices.Contains(got, "install failed; keeping any previously complete version") {
		t.Errorf("warnings = %q, want no failed install", got)
	}
}

// TestEnsureFetchesNothingAfterACustodyRefusal: a custody refusal recorded
// once the first pass ended, here by a Rescan a log handler runs on the
// install's first line, ends the attempt before a byte is fetched, and
// Ensure answers the refusal.
func TestEnsureFetchesNothingAfterACustodyRefusal(t *testing.T) {
	env := newFakeEnv(t)
	var fired atomic.Bool
	results := make(chan rescanResult, 1)
	var m *Manager
	m = env.manager(func(c *Config) {
		c.Logger = newSerialLog(func(r slog.Record) {
			if r.Message == "installing" && fired.CompareAndSwap(false, true) {
				if err := os.Chmod(env.versionsRoot(), 0o777); err != nil {
					t.Errorf("Chmod: %v", err)
				}
				results <- rescanWithin(t, m, 10*time.Second)
			}
		})
	})
	err := m.Ensure(t.Context())
	if !refusedForCustody(err) || env.fetchCount() != 0 {
		t.Errorf("Ensure = %v with %d fetches, want the custody refusal and no fetch", err, env.fetchCount())
	}
	select {
	case r := <-results:
		if !r.answered || r.ok || !refusedForCustody(r.err) {
			t.Errorf("Rescan from the log handler = %+v, want an answer refusing custody", r)
		}
	default:
		t.Fatal("no line \"installing\" reached the log handler")
	}
}

// TestACancelDuringTheDownloadChangesNothing: an Ensure whose caller gives up
// during the download returns the context's error and leaves the version a
// Rescan activated serving, instead of selecting again with a dead context.
func TestACancelDuringTheDownloadChangesNothing(t *testing.T) {
	env := newFakeEnv(t)
	env.placeVersion(prevVersion)
	m := env.manager()
	run := m.run
	m.run = func(ctx context.Context, c *command) ([]byte, error) {
		// As execRunner does: a command does not start on an ended context.
		if err := ctx.Err(); err != nil {
			return nil, &startError{err: err}
		}
		return run(ctx, c)
	}
	if ok, err := m.Rescan(t.Context()); !ok || err != nil {
		t.Fatalf("Rescan = %v, %v", ok, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	env.onFetch = func(io.Writer) error {
		cancel()
		return ctx.Err()
	}
	if err := m.Ensure(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Ensure = %v, want context.Canceled", err)
	}
	if ready, why := m.Ready(); !ready || m.Version() != prevVersion {
		t.Errorf("Ready() = (%v, %v), Version() = %q, want %q still serving", ready, why, m.Version(), prevVersion)
	}
}

// TestARescanLeavesARunningEnsureItsReason: a Rescan that finds nothing while
// EnsureWithRetry downloads or waits for its next attempt does not make Ready
// say that no further attempt is scheduled.
func TestARescanLeavesARunningEnsureItsReason(t *testing.T) {
	env := newFakeEnv(t)
	m := env.manager(func(c *Config) { c.MaxAttempts = 2 })
	rescan := func(when string, want Reason) {
		if r := rescanWithin(t, m, 10*time.Second); !r.answered || r.ok {
			t.Errorf("Rescan %s = %+v, want an answer without a version", when, r)
		}
		if ready, why := m.Ready(); ready || why != want {
			t.Errorf("Ready() after a Rescan %s = %v, %v, want false, %v", when, ready, why, want)
		}
	}
	env.onFetch = func(io.Writer) error {
		if env.fetchCount() == 1 {
			rescan("during the first download", ReasonInstalling)
		} else {
			rescan("during the second download", ReasonRetrying)
		}
		return errors.New("no download")
	}
	m.sleep = func(context.Context, time.Duration) error {
		rescan("between two attempts", ReasonRetrying)
		return nil
	}
	if err := m.EnsureWithRetry(t.Context()); err == nil {
		t.Fatal("EnsureWithRetry = nil, want the failed download")
	}
	if ready, why := m.Ready(); ready || why != ReasonUnavailable {
		t.Errorf("Ready() after the last attempt = %v, %v, want false, %v", ready, why, ReasonUnavailable)
	}
}

// TestAFailedDownloadKeepsWhatARescanActivated: a version the first pass could
// not inspect, which a Rescan activated during the download, still serves when
// the download fails.
func TestAFailedDownloadKeepsWhatARescanActivated(t *testing.T) {
	env := newFakeEnv(t)
	env.placeVersion(prevVersion)
	m := env.manager()
	readDir := m.readDir
	m.readDir = func(path string) ([]fs.DirEntry, error) {
		if path == env.versionDir(prevVersion) && env.fetchCount() == 0 {
			return nil, &fs.PathError{Op: "readdirent", Path: path, Err: syscall.EIO}
		}
		return readDir(path)
	}
	env.onFetch = func(io.Writer) error {
		wantActivated(t, "download", rescanWithin(t, m, 10*time.Second))
		return errors.New("no download")
	}
	if err := m.Ensure(t.Context()); err == nil {
		t.Fatal("Ensure = nil, want the failed download")
	}
	if ready, why := m.Ready(); !ready || m.Version() != prevVersion {
		t.Errorf("Ready() = (%v, %v), Version() = %q, want %q still serving", ready, why, m.Version(), prevVersion)
	}
}
