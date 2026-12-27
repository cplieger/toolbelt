package pin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

const privateFileWarning = "filesafe: private file is not shown owner-only"

func warnings(logs *logRecorder) int {
	n := 0
	for _, msg := range logs.messages(slog.LevelWarn) {
		if msg == privateFileWarning {
			n++
		}
	}
	return n
}

// replayWarns replays opts, recorded from a filesafe call, through a real
// write: the appended group-readable mode makes filesafe warn on the logger
// the options carry, and only there.
func replayWarns(t *testing.T, opts []filesafe.WriteOption, logs *logRecorder) bool {
	t.Helper()
	before := warnings(logs)
	opts = append(slices.Clone(opts), filesafe.WithMode(0o640))
	if _, err := filesafe.WriteFile(t.Context(), filepath.Join(t.TempDir(), "replay"), []byte("x"), opts...); err != nil {
		t.Fatalf("Setup: replay write: %v", err)
	}
	return warnings(logs) > before
}

// TestStateRecordLogsOnTheConfiguredLogger: the options of the state record's
// write and of the sweep of stale temps beside it, replayed, warn on
// Config.Logger and never on slog.Default. The sweep wrapped is New's own.
func TestStateRecordLogsOnTheConfiguredLogger(t *testing.T) {
	defaultLogs := captureLogs(t)
	configured := &logRecorder{}
	env := newFakeEnv(t)
	m := env.manager(func(c *Config) { c.Logger = slog.New(configured) })
	var mu sync.Mutex
	var writes, sweeps [][]filesafe.WriteOption
	write, sweep := m.writeInRoot, m.sweep
	m.writeInRoot = func(ctx context.Context, root *os.Root, name string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
		mu.Lock()
		writes = append(writes, opts)
		mu.Unlock()
		return write(ctx, root, name, data, opts...)
	}
	m.sweep = func(ctx context.Context, root *os.Root, maxAge time.Duration, opts ...filesafe.SweepOption) (filesafe.SweepResult, error) {
		// WithLogger is an Option, so a sweep's logger replays as a write's.
		var asWrite []filesafe.WriteOption
		for _, o := range opts {
			if w, ok := o.(filesafe.WriteOption); ok {
				asWrite = append(asWrite, w)
			}
		}
		mu.Lock()
		sweeps = append(sweeps, asWrite)
		mu.Unlock()
		return sweep(ctx, root, maxAge, opts...)
	}
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(writes) == 0 || len(sweeps) == 0 {
		t.Errorf("%d state writes and %d temp sweeps, want both", len(writes), len(sweeps))
	}
	for i, opts := range sweeps {
		if !replayWarns(t, opts, configured) {
			t.Errorf("temp sweep %d's options did not warn on Config.Logger", i)
		}
	}
	// makeTree says once who else can write there.
	for i, opts := range writes {
		if replayWarns(t, opts, configured) {
			t.Errorf("state write %d's options warned on Config.Logger, which would repeat at every write", i)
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
