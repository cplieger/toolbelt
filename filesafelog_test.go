package toolbelt

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/slogx/capture"
)

const privateFileWarning = "filesafe: private file is not shown owner-only"

// replayWarns replays opts, recorded from an engine write, through a real
// write: the appended group-readable mode makes filesafe warn on the logger
// the options carry, and only there.
func replayWarns(t *testing.T, opts []filesafe.WriteOption, logs *logCapture) bool {
	t.Helper()
	warned := func() int {
		n := 0
		for _, line := range logs.all() {
			if strings.Contains(line, privateFileWarning) {
				n++
			}
		}
		return n
	}
	before := warned()
	replay := append(slices.Clone(opts), filesafe.WithMode(0o640))
	if _, err := filesafe.WriteFile(t.Context(), filepath.Join(t.TempDir(), "replay"), []byte("x"), replay...); err != nil {
		t.Fatalf("Setup: replay write: %v", err)
	}
	return warned() > before
}

func recordWrites(t *testing.T) func() map[string][]filesafe.WriteOption {
	t.Helper()
	var mu sync.Mutex
	got := map[string][]filesafe.WriteOption{}
	swapBarriers(t, nil, nil, func(ctx context.Context, path string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
		mu.Lock()
		got[path] = opts
		mu.Unlock()
		return filesafe.WriteFile(ctx, path, data, opts...)
	})
	return func() map[string][]filesafe.WriteOption {
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(got)
	}
}

func serveCatalog(t *testing.T, c *Catalog) string {
	t.Helper()
	body := catalogJSON(t, c)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestEngineFileWritesLogOnTheEngineLogger: the options of the writes of
// tools.json, the state file and the catalog cache, replayed, warn on the
// engine's logger and never on slog.Default. Not parallel: it replaces
// publishFile and slog.Default.
func TestEngineFileWritesLogOnTheEngineLogger(t *testing.T) {
	engineLogs, defaultLogs := &logCapture{}, &logCapture{}
	capture.SwapDefault(t, slog.New(defaultLogs))
	written := recordWrites(t)

	dir := t.TempDir()
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(engineLogs)})
	if err != nil {
		t.Fatalf("Setup: New: %v", err)
	}
	shutdownForTest(t, e)
	if err := e.store.MutateState(func(*State) {}); err != nil {
		t.Fatalf("Setup: MutateState: %v", err)
	}
	// The production client refuses loopback, so the cache write runs on a
	// refresh engine built with the same logger.
	cacheDir := t.TempDir()
	r := newRefreshEngine(t, &Config{
		ConfigDir: cacheDir, ToolsDir: filepath.Join(cacheDir, "tools"), Logger: slog.New(engineLogs),
		CatalogPath: writeBaked(t, cacheDir, bigCatalog("old-marker", "gen-old")),
		Refresh:     &CatalogRefresh{URL: serveCatalog(t, bigCatalog("new-marker", "gen-new"))},
	})
	if final := refreshAndWait(t, r); final.State != JobDone {
		t.Fatalf("Setup: refresh job = %s (%s)", final.State, final.Error)
	}

	got := written()
	for _, path := range []string{e.store.manifestPath, e.store.statePath, filepath.Join(cacheDir, cachedCatalogName)} {
		opts, ok := got[path]
		if !ok {
			t.Errorf("%s was never written", filepath.Base(path))
			continue
		}
		if !replayWarns(t, opts, engineLogs) {
			t.Errorf("replaying %s's write options logged no %q on the engine's logger", filepath.Base(path), privateFileWarning)
		}
	}
	if defaultLogs.has(privateFileWarning) {
		t.Errorf("slog.Default logs = %q, want no filesafe warning", defaultLogs.all())
	}
}

// TestCatalogCacheWriteStopsWithTheRefresh: the cache write runs under the
// refresh job's context, so a refresh cancelled while its write is pending
// leaves no cache. Not parallel: it replaces publishFile.
func TestCatalogCacheWriteStopsWithTheRefresh(t *testing.T) {
	at, resume := make(chan struct{}), make(chan struct{})
	var once, released sync.Once
	swapBarriers(t, nil, nil, func(ctx context.Context, path string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
		if filepath.Base(path) == cachedCatalogName {
			once.Do(func() { close(at) })
			<-resume
		}
		return filesafe.WriteFile(ctx, path, data, opts...)
	})
	dir := t.TempDir()
	e := newRefreshEngine(t, &Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"),
		CatalogPath: writeBaked(t, dir, bigCatalog("old-marker", "gen-old")),
		Refresh:     &CatalogRefresh{URL: serveCatalog(t, bigCatalog("new-marker", "gen-new"))},
	})
	release := func() { released.Do(func() { close(resume) }) }
	t.Cleanup(release)
	jv, err := e.RefreshCatalog()
	if err != nil {
		t.Fatalf("RefreshCatalog: %v", err)
	}
	select {
	case <-at:
	case <-time.After(30 * time.Second):
		t.Fatal("Setup: the refresh never reached its cache write")
	}
	if !e.CancelJob(jv.ID) {
		t.Fatal("Setup: CancelJob found no running refresh")
	}
	release()
	waitJob(t, e, jv.ID)
	if _, err := os.Stat(filepath.Join(dir, cachedCatalogName)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("cache after a refresh cancelled at its write: stat = %v, want none written", err)
	}
}
