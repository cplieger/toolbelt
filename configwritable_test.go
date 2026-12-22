package toolbelt

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/slogx/capture"
)

// probeCall records what New asked the config-dir probe for.
type probeCall struct {
	dir  string
	opts []filesafe.WriteOption
}

// stubProbe replaces the config-dir probe for one test. A root test process
// writes through a 0o555 directory, so a refused probe has to be staged.
func stubProbe(t *testing.T, res filesafe.ProbeResult) *[]probeCall {
	t.Helper()
	orig := probeWritable
	t.Cleanup(func() { probeWritable = orig })
	var calls []probeCall
	probeWritable = func(_ context.Context, dir string, opts ...filesafe.WriteOption) (filesafe.ProbeResult, error) {
		calls = append(calls, probeCall{dir: dir, opts: opts})
		res.Dir = dir
		return res, nil
	}
	return &calls
}

// seededConfigDir returns a ConfigDir that already holds a manifest, the case
// New writes nothing for.
func seededConfigDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools")})
	if err != nil {
		t.Fatalf("Setup: first New: %v", err)
	}
	shutdownForTest(t, e)
	return dir
}

func TestNew_RefusesUnwritableConfigDir(t *testing.T) {
	cases := []struct {
		name     string
		res      filesafe.ProbeResult
		wantIs   error
		wantText string
	}{
		{
			name:     "read_only_volume",
			res:      filesafe.ProbeResult{Phase: filesafe.ProbePhaseCreate, Err: syscall.EROFS},
			wantIs:   syscall.EROFS,
			wantText: "is not writable (create probe file failed)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := seededConfigDir(t)
			calls := stubProbe(t, tc.res)
			e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools")})
			if err == nil {
				shutdownForTest(t, e)
				t.Fatalf("New(ConfigDir=%q) with probe %v = nil error, want refusal", dir, tc.res.Err)
			}
			if !errors.Is(err, tc.wantIs) {
				t.Errorf("New error = %v, want errors.Is %v", err, tc.wantIs)
			}
			if strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), "ConfigDir "+tc.wantText) {
				t.Errorf("New error = %q, want it to contain %q and not the path %q", err, "ConfigDir "+tc.wantText, dir)
			}
			if len(*calls) != 1 || (*calls)[0].dir != dir {
				t.Errorf("probe calls = %+v, want one for %q", *calls, dir)
			}
		})
	}
}

// TestNew_WarnsOnProbeTeardownFailure: a probe that wrote and flushed but
// could not unlink proves the store's rename-published writes will succeed.
func TestNew_WarnsOnProbeTeardownFailure(t *testing.T) {
	dir := seededConfigDir(t)
	stubProbe(t, filesafe.ProbeResult{
		Phase: filesafe.ProbePhaseRemove, Err: syscall.EBUSY, Name: ".probe-leftover", Leaked: true,
	})
	logs := &logCapture{}
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(logs)})
	if err != nil {
		t.Fatalf("New(ConfigDir=%q) with a teardown-only probe failure = %v, want success", dir, err)
	}
	shutdownForTest(t, e)
	if !logs.has("WARN", "stage=remove probe file", "name=.probe-leftover", "leaked=true", "reason=device or resource busy") {
		t.Errorf("logs = %q, want a WARN naming stage, name, leaked and reason", logs.all())
	}
	for _, line := range logs.all() {
		if strings.Contains(line, dir) {
			t.Errorf("log line carries a server path: %q", line)
		}
	}
}

// TestNew_ProbesConfigDirWithEngineFileMode replays the probe's options
// through a real write over a 0o640 baseline, so options that drop
// WithMode(engineFileMode) leave the replayed file at 0o640.
func TestNew_ProbesConfigDirWithEngineFileMode(t *testing.T) {
	dir := seededConfigDir(t)
	calls := stubProbe(t, filesafe.ProbeResult{})
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools")})
	if err != nil {
		t.Fatalf("New(ConfigDir=%q) = %v, want success", dir, err)
	}
	shutdownForTest(t, e)
	if len(*calls) != 1 {
		t.Fatalf("probe calls = %d, want 1", len(*calls))
	}
	replay := filepath.Join(t.TempDir(), "replay")
	opts := append([]filesafe.WriteOption{filesafe.WithMode(0o640)}, (*calls)[0].opts...)
	if _, err := filesafe.WriteFile(t.Context(), replay, []byte("x"), opts...); err != nil {
		t.Fatalf("Setup: replay write: %v", err)
	}
	info, err := os.Stat(replay)
	if err != nil {
		t.Fatalf("Setup: stat replay: %v", err)
	}
	if got := info.Mode().Perm(); got != engineFileMode {
		t.Errorf("replayed probe options wrote mode %v, want %v", got, engineFileMode)
	}
}

// TestNew_ProbesConfigDirOnTheEngineLogger replays the probe's options through
// a real write at a group-readable mode, which filesafe warns about on the
// logger its options carry: the warning reaches the engine's logger, and
// slog.Default sees none.
func TestNew_ProbesConfigDirOnTheEngineLogger(t *testing.T) {
	dir := seededConfigDir(t)
	calls := stubProbe(t, filesafe.ProbeResult{})
	engineLogs, defaultLogs := &logCapture{}, &logCapture{}
	capture.SwapDefault(t, slog.New(defaultLogs))
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(engineLogs)})
	if err != nil {
		t.Fatalf("New(ConfigDir=%q) = %v, want success", dir, err)
	}
	shutdownForTest(t, e)
	if len(*calls) != 1 {
		t.Fatalf("probe calls = %d, want 1", len(*calls))
	}
	opts := append(slices.Clone((*calls)[0].opts), filesafe.WithMode(0o640))
	if _, err := filesafe.WriteFile(t.Context(), filepath.Join(t.TempDir(), "replay"), []byte("x"), opts...); err != nil {
		t.Fatalf("Setup: replay write: %v", err)
	}
	const warning = "filesafe: private file is not shown owner-only"
	if !engineLogs.has("WARN", warning) {
		t.Errorf("engine logs = %q, want filesafe's %q", engineLogs.all(), warning)
	}
	if defaultLogs.has(warning) {
		t.Errorf("slog.Default logs = %q, want no filesafe warning", defaultLogs.all())
	}
}
