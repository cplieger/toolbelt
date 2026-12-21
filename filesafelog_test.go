package toolbelt

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/slogx/capture"
)

// TestEngineFileWritesLogOnTheEngineLogger replays the options of the writes
// of tools.json, the state file and the catalog cache through a real write at
// a group-readable mode, which filesafe warns about on the logger its options
// carry: each warning reaches the engine's logger, and slog.Default sees none.
// Not parallel: it replaces publishFile and slog.Default.
func TestEngineFileWritesLogOnTheEngineLogger(t *testing.T) {
	engineLogs, defaultLogs := &logCapture{}, &logCapture{}
	capture.SwapDefault(t, slog.New(defaultLogs))
	var mu sync.Mutex
	got := map[string][]filesafe.WriteOption{}
	swapBarriers(t, nil, nil, func(ctx context.Context, path string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
		mu.Lock()
		got[filepath.Base(path)] = opts
		mu.Unlock()
		return filesafe.WriteFile(ctx, path, data, opts...)
	})
	fresh := catalogJSON(t, bigCatalog("new-marker", "gen-new"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(fresh)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	e := newRefreshEngine(t, &Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(engineLogs),
		CatalogPath: writeBaked(t, dir, bigCatalog("old-marker", "gen-old")),
		Refresh:     &CatalogRefresh{URL: srv.URL},
	})
	if final := refreshAndWait(t, e); final.State != JobDone {
		t.Fatalf("Setup: refresh job = %s (%s)", final.State, final.Error)
	}
	if err := e.store.MutateState(func(*State) {}); err != nil {
		t.Fatalf("Setup: MutateState: %v", err)
	}
	const warning = "filesafe: private file is not shown owner-only"
	warned := func() int {
		n := 0
		for _, line := range engineLogs.all() {
			if strings.Contains(line, warning) {
				n++
			}
		}
		return n
	}
	mu.Lock()
	defer mu.Unlock()
	for _, name := range []string{manifestFile, stateFile, cachedCatalogName} {
		opts, ok := got[name]
		if !ok {
			t.Errorf("%s was never written", name)
			continue
		}
		before := warned()
		replay := append(slices.Clone(opts), filesafe.WithMode(0o640))
		if _, err := filesafe.WriteFile(t.Context(), filepath.Join(t.TempDir(), "replay"), []byte("x"), replay...); err != nil {
			t.Fatalf("Setup: replay write: %v", err)
		}
		if warned() == before {
			t.Errorf("replaying %s's write options logged no %q on the engine's logger", name, warning)
		}
	}
	if defaultLogs.has(warning) {
		t.Errorf("slog.Default logs = %q, want no filesafe warning", defaultLogs.all())
	}
}
