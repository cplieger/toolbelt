//go:build linux

package pin

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// privateFileWarning is what filesafe logs, on the logger its options carry,
// for a WithMode write that leaves the file readable by others.
const privateFileWarning = "filesafe: private file is not shown owner-only"

// warnings counts privateFileWarning in logs.
func warnings(logs *logRecorder) int {
	n := 0
	for _, msg := range logs.messages(slog.LevelWarn) {
		if msg == privateFileWarning {
			n++
		}
	}
	return n
}

// replayWarns replays opts, recorded from a filesafe call, through a real write
// at a group-readable mode and reports whether that write logged
// privateFileWarning on logs: only the options' logger can receive it.
func replayWarns(t *testing.T, opts []filesafe.WriteOption, logs *logRecorder) bool {
	t.Helper()
	before := warnings(logs)
	opts = append(slices.Clone(opts), filesafe.WithMode(0o640))
	if _, err := filesafe.WriteFile(t.Context(), filepath.Join(t.TempDir(), "replay"), []byte("x"), opts...); err != nil {
		t.Fatalf("Setup: replay write: %v", err)
	}
	return warnings(logs) > before
}

// TestStateRecordLogsOnTheConfiguredLogger: the state record's write and the
// sweep of stale temps beside it carry Config.Logger, so filesafe's warnings
// land where pin's own lines do. Each call's options, replayed, warn on that
// logger and never on slog.Default.
func TestStateRecordLogsOnTheConfiguredLogger(t *testing.T) {
	defaultLogs := captureLogs(t)
	configured := &logRecorder{}
	env := newFakeEnv(t)
	m := env.manager(func(c *Config) { c.Logger = slog.New(configured) })
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	env.mu.Lock()
	writes, sweeps := slices.Clone(env.writeOpts), slices.Clone(env.sweepOpts)
	env.mu.Unlock()
	if len(writes) == 0 || len(sweeps) == 0 {
		t.Fatalf("writes = %d, sweeps = %d; want the state record's write and sweep", len(writes), len(sweeps))
	}
	for i, opts := range writes {
		if !replayWarns(t, opts, configured) {
			t.Errorf("write %d's options did not warn on Config.Logger", i)
		}
	}
	for i, opts := range sweeps {
		// WithLogger is an Option, so a sweep's logger replays as a write's.
		var asWrite []filesafe.WriteOption
		for _, o := range opts {
			if w, ok := o.(filesafe.WriteOption); ok {
				asWrite = append(asWrite, w)
			}
		}
		if !replayWarns(t, asWrite, configured) {
			t.Errorf("sweep %d's options did not warn on Config.Logger", i)
		}
	}
	if warnings(defaultLogs) > 0 {
		t.Error("filesafe warned on slog.Default, want only Config.Logger")
	}
}

// TestArchiveFetchLogsOnTheLoggerNewResolved: with Config.Logger nil, the
// archive fetch's outbound checks log on slog.Default as it was when New ran,
// as every other line of the manager does, not on a default set later.
func TestArchiveFetchLogsOnTheLoggerNewResolved(t *testing.T) {
	const refused = "ssrf proxy failed"
	atNew := captureLogs(t)
	resolveTo(t, publicAddr)
	env := newFakeEnv(t)
	m, err := New(env.config(func(c *Config) {
		c.Proxy = func(*http.Request) (*url.URL, error) { return nil, errors.New("no proxy") }
	}))
	if err != nil {
		t.Fatal(err)
	}
	later := captureLogs(t)
	if err := m.fetch(t.Context(), weburl.New("https://archive.example.test/a.zip"), io.Discard); err == nil {
		t.Fatal("fetch through a refusing proxy function succeeded")
	}
	if !slices.Contains(atNew.messages(slog.LevelWarn), refused) {
		t.Errorf("logs of the default New resolved = %q, want %q", atNew.messages(slog.LevelWarn), refused)
	}
	if got := later.messages(slog.LevelWarn); slices.Contains(got, refused) {
		t.Errorf("logs of the default set after New = %q, want no %q", got, refused)
	}
}
