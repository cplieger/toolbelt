package toolbelt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/core/filesafe"
)

type publishFileFunc = func(ctx context.Context, path string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error)

// swapBarriers installs sync/write seams for one test and restores them
// afterwards. The seams are package vars, so these tests never run in
// parallel.
func swapBarriers(t *testing.T, file, dir func(string) error, write publishFileFunc) {
	t.Helper()
	origFile, origDir, origWrite := fsyncFile, fsyncDir, publishFile
	t.Cleanup(func() { fsyncFile, fsyncDir, publishFile = origFile, origDir, origWrite })
	if file != nil {
		fsyncFile = file
	}
	if dir != nil {
		fsyncDir = dir
	}
	if write != nil {
		publishFile = write
	}
}

// enospc is the failure these barriers actually see in the field.
func enospc(path string) error {
	return &os.PathError{Op: "fsync", Path: path, Err: syscall.ENOSPC}
}

// TestSyncPath_FlushesFiles pins the real content barrier (the seams above
// stand in for it everywhere else): it flushes a regular file and reports
// a path it cannot open instead of pretending the flush happened.
func TestSyncPath_FlushesFiles(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syncPath(file); err != nil {
		t.Errorf("syncPath(regular file) = %v, want nil", err)
	}
	if err := syncPath(filepath.Join(dir, "nope")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("syncPath(missing) = %v, want fs.ErrNotExist", err)
	}
}

// TestSyncDir_FollowsALinkAndRefusesAFile pins the real directory barrier:
// a symlinked bin/ is a supported layout, so a final symlink to a
// directory is flushed, while a non-directory or a missing name fails, and
// a relative tools dir still reaches filesafe as an absolute path.
func TestSyncDir_FollowsALinkAndRefusesAFile(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "real")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "bin")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		path string
		// wantIs nil says the barrier must succeed: errors.Is(err, nil)
		// holds only for a nil err.
		wantIs error
	}{
		{name: "directory", path: target},
		{name: "symlink to a directory", path: link},
		{name: "relative path", path: "real"},
		{name: "regular file", path: file, wantIs: filesafe.ErrNotDirectory},
		{name: "missing path", path: filepath.Join(base, "nope"), wantIs: fs.ErrNotExist},
	}
	t.Chdir(base)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := syncDir(tc.path)
			if !errors.Is(err, tc.wantIs) {
				t.Fatalf("syncDir(%s) = %v, want an error matching %v", tc.path, err, tc.wantIs)
			}
		})
	}
}

// TestSyncDir_RefusesANotDurableVerdict pins the arm filesafe never takes on
// Linux: a directory sync with no error and no durability is errNotDurable.
func TestSyncDir_RefusesANotDurableVerdict(t *testing.T) {
	orig := flushDir
	t.Cleanup(func() { flushDir = orig })
	flushDir = func(dir string, _ ...filesafe.SyncDirOption) (filesafe.SyncDirResult, error) {
		return filesafe.SyncDirResult{Path: dir}, nil
	}
	if err := syncDir(t.TempDir()); !errors.Is(err, errNotDurable) {
		t.Errorf("syncDir under a not-Durable verdict = %v, want errNotDurable", err)
	}
}

// TestSyncTree_OrdersBarriers pins the publish protocol's ordering: every
// file's contents are flushed before any directory's entry list, and a
// child directory before the parent that names it. A parent flushed first
// could name a child whose contents are still in page cache.
func TestSyncTree_OrdersBarriers(t *testing.T) {
	root := filepath.Join(t.TempDir(), "stage")
	for _, dir := range []string{"a/b", "c"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"top", "a/mid", "a/b/deep", "c/other"} {
		if err := os.WriteFile(filepath.Join(root, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("top", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}

	var order []string
	// record labels a barrier call by the walked path's position under
	// root, so the assertions below read as the tree rather than as temp
	// directory names.
	record := func(kind string) func(string) error {
		return func(p string) error {
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			order = append(order, kind+":"+rel)
			return nil
		}
	}
	swapBarriers(t, record("file"), record("dir"), nil)
	if err := syncTree(root); err != nil {
		t.Fatalf("syncTree: %v", err)
	}

	firstDir := slices.IndexFunc(order, func(s string) bool { return strings.HasPrefix(s, "dir:") })
	for i, entry := range order {
		if strings.HasPrefix(entry, "file:") && i > firstDir {
			t.Fatalf("file barrier %s ran after a directory barrier: %v", entry, order)
		}
	}
	for _, f := range []string{"file:top", "file:a/mid", "file:a/b/deep", "file:c/other"} {
		if !slices.Contains(order, f) {
			t.Errorf("%s never flushed: %v", f, order)
		}
	}
	if slices.Contains(order, "file:link") {
		t.Errorf("symlink flushed as a file: %v", order)
	}
	deep := slices.Index(order, "dir:a/b")
	mid := slices.Index(order, "dir:a")
	if deep < 0 || mid < 0 || deep > mid || slices.Index(order, "dir:.") != len(order)-1 {
		t.Fatalf("directory barriers not deepest-first with root last: %v", order)
	}
}

// TestSyncTree_PropagatesFailure: a barrier failure (ENOSPC) must abort,
// not be swallowed — nothing may be published on its back.
func TestSyncTree_PropagatesFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "stage")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		file func(string) error
		dir  func(string) error
	}{
		{name: "file barrier", file: enospc},
		{name: "directory barrier", dir: enospc},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			swapBarriers(t, tc.file, tc.dir, nil)
			if err := syncTree(root); err == nil || !strings.Contains(err.Error(), "no space left") {
				t.Fatalf("syncTree = %v, want the injected ENOSPC", err)
			}
		})
	}
}

// aquaVersionServer serves a per-version raw artifact plus a matching
// sha256 file, so an install (and an upgrade to another version) runs the
// full download -> verify -> extract -> publish path against a local
// server. The definition it returns points at that server.
func aquaVersionServer(t *testing.T) *AquaPackage {
	t.Helper()
	payload := func(ver string) string { return "#!/bin/sh\necho tool " + ver + "\n" }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := filepath.Base(r.URL.Path)
		switch {
		case strings.HasPrefix(base, "sums_"):
			ver := strings.TrimSuffix(strings.TrimPrefix(base, "sums_"), ".txt")
			sum := sha256.Sum256([]byte(payload(ver)))
			fmt.Fprintf(w, "%s  tool_%s.raw\n", hex.EncodeToString(sum[:]), ver)
		case strings.HasPrefix(base, "tool_"):
			ver := strings.TrimSuffix(strings.TrimPrefix(base, "tool_"), ".raw")
			_, _ = w.Write([]byte(payload(ver)))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return &AquaPackage{
		Type: aquaTypeHTTP, RepoOwner: "o", RepoName: "tool",
		URL:      srv.URL + "/tool_{{trimV .Version}}.raw",
		Format:   formatRaw,
		Files:    []AquaFile{{Name: "tool"}},
		Checksum: &AquaChecksum{Type: aquaTypeHTTP, URL: srv.URL + "/sums_{{trimV .Version}}.txt", Algorithm: "sha256"},
	}
}

// installVersion drives one install of tool at ver through the engine.
func installVersion(t *testing.T, e *Engine, ver string) *Job {
	t.Helper()
	m, err := e.store.LoadManifest()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := m.Tools["tool"]; !exists {
		job, aerr := e.Add(t.Context(), &AddRequest{Name: "tool", Version: ver})
		if aerr != nil {
			t.Fatal(aerr)
		}
		return waitJob(t, e, job.ID)
	}
	job, perr := e.Patch("tool", PatchRequest{Version: &ver})
	if perr != nil || job == nil {
		t.Fatalf("patch to %s: job=%v err=%v", ver, job, perr)
	}
	return waitJob(t, e, job.ID)
}

// TestInstall_PublishBarriersAreWired pins that the publish path actually
// runs the protocol: every extracted file's contents, the staging dir
// before the rename that publishes it, the version parent after it, and
// the bin dir that carries the PATH symlink.
func TestInstall_PublishBarriersAreWired(t *testing.T) {
	aq := aquaVersionServer(t)
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{
		"tool": {Name: "tool", Source: "aqua:o/tool", Aqua: aq},
	}})
	captureLogs(e)

	var files, dirs []string
	swapBarriers(t,
		func(p string) error { files = append(files, p); return syncPath(p) },
		func(p string) error { dirs = append(dirs, p); return syncDir(p) },
		nil)

	if final := installVersion(t, e, "v1.0.0"); final.State != JobDone {
		t.Fatalf("install = %+v tail=%v", final, final.OutputTail)
	}

	optRoot := filepath.Join(e.toolsDir, "opt", "tool")
	staging := residue(filepath.Join(optRoot, "v1.0.0"), stagingSuffix)
	wantDirs := []string{staging, optRoot, e.binDir()}
	for _, want := range wantDirs {
		if !slices.Contains(dirs, want) {
			t.Errorf("directory barrier missing for %s: %v", want, dirs)
		}
	}
	if slices.Index(dirs, staging) > slices.Index(dirs, optRoot) {
		t.Errorf("staging dir flushed after the publish barrier: %v", dirs)
	}
	if !slices.Contains(files, filepath.Join(staging, "tool")) {
		t.Errorf("extracted file never flushed: %v", files)
	}
	// And the state record landed durably (the real writer ran).
	if st := mustState(t, e.store).Tools["tool"]; st.InstalledVersion != "v1.0.0" {
		t.Errorf("state = %+v", st)
	}
}

// TestInstall_SyncFailureRetainsPreviousVersion: a barrier failure at any
// point of the publish or state-write protocol — ENOSPC included — fails
// the install and never destroys the recovery point. Through the publish
// barriers the previous version stays live outright (tree, state row, and
// the symlink on PATH). Once the tree is published, a failing state write
// still fails the install and, decisively, does NOT prune: this engine is
// configured to keep no previous versions, so a successful install would
// have deleted v1.0.0 — retention pruning running only after the state
// record is durable is what keeps it on disk for the retry to fall back to.
func TestInstall_SyncFailureRetainsPreviousVersion(t *testing.T) {
	cases := []struct {
		name string
		file func(string) error
		dir  func(string) error
		// write nil = the real writer.
		write publishFileFunc
		// wantErr is a substring of the failed job's error.
		wantErr string
		// wantState is the version tools-state.json must report after
		// the failure, and wantLink the version bin/tool must resolve to
		// (empty = any live target, the publish already completed).
		wantState string
		wantLink  string
	}{
		{
			name:      "staged file contents",
			file:      func(p string) error { return enospc(p) },
			wantErr:   "flush staged install",
			wantState: "v1.0.0", wantLink: "v1.0.0",
		},
		{
			name: "staging dir before the rename",
			dir: func(p string) error {
				if strings.HasSuffix(p, stagingSuffix) {
					return enospc(p)
				}
				return syncDir(p)
			},
			wantErr:   "flush staged install",
			wantState: "v1.0.0", wantLink: "v1.0.0",
		},
		{
			name: "parent dir after the rename",
			dir: func(p string) error {
				if filepath.Base(p) == "tool" && filepath.Base(filepath.Dir(p)) == "opt" {
					return enospc(p)
				}
				return syncDir(p)
			},
			wantErr:   "commit install",
			wantState: "v1.0.0", wantLink: "v1.0.0",
		},
		{
			name: "bin dir carrying the PATH symlink",
			dir: func(p string) error {
				if filepath.Base(p) == "bin" {
					return enospc(p)
				}
				return syncDir(p)
			},
			wantErr:   "declared file files[0] could not be linked: commit bin link tool: no space left on device",
			wantState: "v1.0.0", wantLink: "v1.0.0",
		},
		{
			name: "state write fails",
			write: func(ctx context.Context, path string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
				if strings.HasSuffix(path, "tools-state.json") {
					return filesafe.Result{}, &os.PathError{Op: "write", Path: path, Err: syscall.ENOSPC}
				}
				return filesafe.WriteFile(ctx, path, data, opts...)
			},
			wantErr:   "record install state",
			wantState: "v1.0.0",
		},
		{
			// filesafe's landed-but-undurable case: the bytes are
			// correct, their survival is not promised. Still an install
			// failure (so the job retries and rewrites), and still no
			// prune of the previous tree.
			name: "state write lands but is not durable",
			write: func(ctx context.Context, path string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
				if strings.HasSuffix(path, "tools-state.json") {
					if _, err := filesafe.WriteFile(ctx, path, data, opts...); err != nil {
						return filesafe.Result{}, err
					}
					return filesafe.Result{}, nil
				}
				return filesafe.WriteFile(ctx, path, data, opts...)
			},
			wantErr:   "record install state",
			wantState: "v2.0.0",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			aq := aquaVersionServer(t)
			e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{
				"tool": {Name: "tool", Source: "aqua:o/tool", Aqua: aq},
			}})
			captureLogs(e)
			e.keepVersions = -1 // retain nothing: a clean install WOULD prune v1.0.0

			if final := installVersion(t, e, "v1.0.0"); final.State != JobDone {
				t.Fatalf("baseline install = %+v tail=%v", final, final.OutputTail)
			}
			swapBarriers(t, tc.file, tc.dir, tc.write)

			final := installVersion(t, e, "v2.0.0")
			if final.State != JobFailed || !strings.Contains(final.Error, tc.wantErr) {
				t.Fatalf("install = %+v, want failure containing %q", final, tc.wantErr)
			}
			// The recovery point survives: the previous tree was not pruned.
			prev := filepath.Join(e.toolsDir, "opt", "tool", "v1.0.0")
			if _, err := os.Stat(prev); err != nil {
				t.Errorf("previous version tree lost: %v", err)
			}
			if got := mustState(t, e.store).Tools["tool"].InstalledVersion; got != tc.wantState {
				t.Errorf("state installed_version = %q, want %q", got, tc.wantState)
			}
			target, err := filepath.EvalSymlinks(filepath.Join(e.binDir(), "tool"))
			switch {
			case err != nil:
				t.Errorf("bin symlink no longer resolves: %v", err)
			case tc.wantLink != "" && !strings.Contains(target, tc.wantLink):
				t.Errorf("bin symlink = %s, want the %s tree", target, tc.wantLink)
			}
		})
	}
}

// TestInstall_AlreadyInstalledStateWriteFailureFailsTheJob: a job that finds
// the row installed but cannot clear its recorded error must fail, or it
// reports done while last_error keeps the earlier reason.
func TestInstall_AlreadyInstalledStateWriteFailureFailsTheJob(t *testing.T) {
	e := newTestEngine(t, nil)
	captureLogs(e)
	addManual(t, e, "tt", nil)
	const reason = "install command failed: exit status 1"
	if err := e.store.setToolStatus("tt", func(s *ToolStatus) { s.LastError = reason }); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	swapBarriers(t, nil, nil, func(ctx context.Context, path string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
		if strings.HasSuffix(path, "tools-state.json") {
			return filesafe.Result{}, &os.PathError{Op: "write", Path: path, Err: syscall.ENOSPC}
		}
		return filesafe.WriteFile(ctx, path, data, opts...)
	})

	job, err := e.Install("tt")
	if err != nil {
		t.Fatalf("Install = %v", err)
	}
	final := waitJob(t, e, job.ID)

	if final.State != JobFailed || !strings.Contains(final.Error, "record install state") {
		t.Errorf("job = %s (%q), want failed containing %q", final.State, final.Error, "record install state")
	}
	if got := inventoryRow(t, e, "tt").LastError; got != reason {
		t.Errorf("last_error = %q, want the earlier reason %q kept", got, reason)
	}
}

// TestMutateState_ReportsWriteFailures: the state file is the engine's
// durability record, so a failed write and a landed-but-not-durable write
// are both errors the caller must see, and neither may corrupt the
// previous content.
func TestMutateState_ReportsWriteFailures(t *testing.T) {
	cases := []struct {
		name    string
		write   publishFileFunc
		wantErr string
	}{
		{
			name: "write error",
			write: func(_ context.Context, path string, _ []byte, _ ...filesafe.WriteOption) (filesafe.Result, error) {
				return filesafe.Result{}, enospc(path)
			},
			wantErr: "no space left",
		},
		{
			name: "not durable",
			write: func(context.Context, string, []byte, ...filesafe.WriteOption) (filesafe.Result, error) {
				return filesafe.Result{}, nil
			},
			wantErr: "not durable",
		},
		{
			name:  "durable write succeeds",
			write: filesafe.WriteFile,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newStore(t.TempDir(), nil, slog.Default())
			if err := st.initFiles(); err != nil {
				t.Fatal(err)
			}
			swapBarriers(t, nil, nil, tc.write)
			err := st.setToolStatus("tool", func(s *ToolStatus) { s.InstalledVersion = "1.0.0" })
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("setToolStatus = %v, want nil", err)
				}
				if got := mustState(t, st).Tools["tool"].InstalledVersion; got != "1.0.0" {
					t.Fatalf("state not persisted: %q", got)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("setToolStatus = %v, want an error containing %q", err, tc.wantErr)
			}
			if _, recorded := mustState(t, st).Tools["tool"]; recorded {
				t.Fatal("a failed state write left a recorded row")
			}
		})
	}
}

// TestMutateManifest_ReportsWriteFailures is the manifest half of the
// rule above, and it is deliberately different: a manifest write that
// LANDED without reaching stable storage is reported and tolerated (the
// file is user intent, re-read per operation), while a write that did not
// land at all must reach the caller. Swallowing that one would report a
// tool as enabled to the operator with nothing on disk saying so.
func TestMutateManifest_ReportsWriteFailures(t *testing.T) {
	cases := []struct {
		name     string
		write    publishFileFunc
		wantErr  string
		wantWarn bool
	}{
		{
			name: "write error",
			write: func(_ context.Context, path string, _ []byte, _ ...filesafe.WriteOption) (filesafe.Result, error) {
				return filesafe.Result{}, enospc(path)
			},
			wantErr: "no space left",
		},
		{
			name: "landed but not durable",
			write: func(ctx context.Context, path string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
				res, err := filesafe.WriteFile(ctx, path, data, opts...)
				res.Durable = false
				return res, err
			},
			wantWarn: true,
		},
		{
			name:  "durable write succeeds",
			write: filesafe.WriteFile,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := &logCapture{}
			st := newStore(t.TempDir(), nil, slog.New(logs))
			if err := st.initFiles(); err != nil {
				t.Fatal(err)
			}
			swapBarriers(t, nil, nil, tc.write)

			err := st.MutateManifest(func(m *Manifest) error {
				m.Tools["tool"] = Tool{Source: SourceManual, Install: "true"}
				return nil
			})
			if tc.wantErr == "" && err != nil {
				t.Errorf("MutateManifest = %v, want nil", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("MutateManifest = %v, want an error containing %q", err, tc.wantErr)
			}
			if got := logs.has("WARN", "manifest write not durable"); got != tc.wantWarn {
				t.Errorf("durability warning logged = %v, want %v (lines %v)", got, tc.wantWarn, logs.all())
			}
			if tc.wantErr == "" {
				onDisk, err := os.ReadFile(st.manifestPath)
				if err != nil {
					t.Fatalf("read tools.json: %v", err)
				}
				var m Manifest
				if err := json.Unmarshal(onDisk, &m); err != nil {
					t.Fatalf("parse tools.json: %v", err)
				}
				if got := m.Tools["tool"]; got.Source != SourceManual || got.Install != "true" {
					t.Errorf("tools.json row tool = %+v, want the edited manual row", got)
				}
			}
		})
	}
}

// filesafe's errors name no path, so the engine's own store writes name the
// file that failed, by base name: an operator reading the log has to know
// which one, and the text reaches job records and the engine's log lines.
func TestStoreWriteErrors_NameTheFile(t *testing.T) {
	failing := func(context.Context, string, []byte, ...filesafe.WriteOption) (filesafe.Result, error) {
		return filesafe.Result{}, syscall.ENOSPC
	}
	swapBarriers(t, nil, nil, failing)
	dir := t.TempDir()
	s := newStore(dir, nil, slog.New(slog.DiscardHandler))
	checks := map[string]error{
		"manifest commit": s.commitManifestLocked([]byte(`{"version":2,"tools":{}}`)),
		"WriteManifest":   WriteManifest(dir, []byte(`{"version":2,"tools":{}}`)),
	}
	for name, err := range checks {
		t.Run(name, func(t *testing.T) {
			if !errors.Is(err, syscall.ENOSPC) || !strings.Contains(err.Error(), manifestFile) || strings.Contains(err.Error(), dir) {
				t.Errorf("error = %v, want ENOSPC naming %s and no host path", err, manifestFile)
			}
		})
	}
}
