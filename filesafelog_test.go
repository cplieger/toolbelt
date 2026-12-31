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
	"sync"
	"testing"
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/slogx/capture"
)

const privateFileWarning = "filesafe.file.reachable"

// recordWrites replaces publishFile with a real write that also replays the
// write's options on a group-readable file, which makes filesafe warn on the
// logger they carry at the moment of the write. It returns the paths written.
func recordWrites(t *testing.T) func() (paths map[string]bool) {
	t.Helper()
	replay := filepath.Join(t.TempDir(), "replay")
	var mu sync.Mutex
	got := map[string]bool{}
	swapBarriers(t, nil, nil, func(ctx context.Context, path string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
		res, err := filesafe.WriteFile(ctx, path, data, opts...)
		if err != nil {
			return res, err
		}
		if _, err := filesafe.WriteFile(ctx, replay, []byte("x"), append(slices.Clone(opts), filesafe.WithMode(0o640))...); err != nil {
			return res, err
		}
		mu.Lock()
		got[path] = true
		mu.Unlock()
		return res, nil
	})
	return func() map[string]bool {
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

// TestEngineFileWritesDoNotRepeatWhoCanWrite: filesafe's own warning about a
// file others can reach stays silent at every write of tools.json, the state
// file and the catalog cache, since New says once who can write to the folder.
// Not parallel: it replaces publishFile and slog.Default.
func TestEngineFileWritesDoNotRepeatWhoCanWrite(t *testing.T) {
	logs := &logCapture{}
	capture.SwapDefault(t, slog.New(logs))
	written := recordWrites(t)

	dir := t.TempDir()
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: slog.New(logs)})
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
		ConfigDir: cacheDir, ToolsDir: filepath.Join(cacheDir, "tools"), Logger: slog.New(logs),
		CatalogPath: writeBaked(t, cacheDir, bigCatalog("old-marker", "gen-old")),
		Refresh:     &CatalogRefresh{URL: serveCatalog(t, bigCatalog("new-marker", "gen-new"))},
	})
	if final := refreshAndWait(t, r); final.State != JobDone {
		t.Fatalf("Setup: refresh job = %s (%s)", final.State, final.Error)
	}

	paths := written()
	for _, path := range []string{e.store.manifestPath, e.store.statePath, filepath.Join(cacheDir, cachedCatalogName)} {
		if !paths[path] {
			t.Errorf("%s was never written", filepath.Base(path))
		}
	}
	control := &logCapture{}
	if _, err := filesafe.WriteFile(t.Context(), filepath.Join(t.TempDir(), "shown"), []byte("x"), filesafe.WithMode(0o640), filesafe.WithLogger(slog.New(control))); err != nil || !control.has(privateFileWarning) {
		t.Fatalf("filesafe does not warn with %q any more: %v, %v", privateFileWarning, control.all(), err)
	}
	if logs.has(privateFileWarning) {
		t.Errorf("logs = %q, want no line of filesafe's about a file's reach", logs.all())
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
