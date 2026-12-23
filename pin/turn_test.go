package pin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// callOnLog is a log handler that calls fn with each record before it
// returns, as an app's own handler may.
type callOnLog func(r slog.Record)

func (callOnLog) Enabled(context.Context, slog.Level) bool { return true }

func (f callOnLog) Handle(_ context.Context, r slog.Record) error { //nolint:gocritic // hugeParam: slog.Handler's own signature
	f(r)
	return nil
}

func (f callOnLog) WithAttrs([]slog.Attr) slog.Handler { return f }
func (f callOnLog) WithGroup(string) slog.Handler      { return f }

// rescanWithin calls m.Rescan from another goroutine and reports whether it
// answered within d.
func rescanWithin(t *testing.T, m *Manager, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = m.Rescan(t.Context())
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// TestALogHandlerMayCallRescan: a log handler that calls Rescan when a line
// logged in the operation slot reaches it gets its answer at once, for a line
// of Ensure's first pass, of its second pass and of a Rescan: each reaches
// the logger once the slot is free.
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
			var armed, fired atomic.Bool
			answered := make(chan bool, 1)
			var m *Manager
			m = env.manager(func(c *Config) {
				c.Logger = slog.New(callOnLog(func(r slog.Record) {
					if armed.Load() && r.Message == tc.message && fired.CompareAndSwap(false, true) {
						answered <- rescanWithin(t, m, 10*time.Second)
					}
				}))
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
			case ok := <-answered:
				if !ok {
					t.Error("Rescan from the log handler still waited on the operation slot after 10s")
				}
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
	var fired atomic.Bool
	answered := make(chan bool, 1)
	var m *Manager
	m, err := New(env.config(func(c *Config) {
		c.Proxy = func(*http.Request) (*url.URL, error) {
			if fired.CompareAndSwap(false, true) {
				answered <- rescanWithin(t, m, 10*time.Second)
			}
			return nil, errors.New("no proxy")
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Ensure(t.Context()); err == nil {
		t.Fatal("Ensure through a refusing proxy function succeeded")
	}
	select {
	case ok := <-answered:
		if !ok {
			t.Error("Rescan from the proxy function still waited on the operation slot after 10s")
		}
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
