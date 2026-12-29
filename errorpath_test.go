package toolbelt

import (
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/core/filesafe"
)

// TestInstallFailuresNameNoServerPath pins that an install failing on a file
// under ToolsDir names the step and the file relative to ToolsDir, with the
// operating system's reason, never an absolute path: in the job error, the
// stored last_error and the chain Job.Err returns.
func TestInstallFailuresNameNoServerPath(t *testing.T) {
	cases := []struct {
		name    string
		fault   func(t *testing.T, e *Engine)
		wantErr string
		wantIs  error
	}{
		{
			name: "the download directory cannot be created",
			fault: func(t *testing.T, e *Engine) {
				if err := os.RemoveAll(e.toolsDir); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(e.toolsDir, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "create the download directory: not a directory",
			wantIs:  syscall.ENOTDIR,
		},
		{
			name: "the version directory cannot be published",
			fault: func(t *testing.T, e *Engine) {
				dir := filepath.Join(e.toolsDir, "opt", "tool")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("gone", filepath.Join(dir, versionDirName("v1.0.0"))); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "publish tool v1.0.0: not a directory",
			wantIs:  syscall.ENOTDIR,
		},
		{
			name: "the staged tree is not committed",
			fault: func(t *testing.T, _ *Engine) {
				orig := flushDir
				t.Cleanup(func() { flushDir = orig })
				flushDir = func(string, ...filesafe.SyncDirOption) (filesafe.SyncDirResult, error) {
					return filesafe.SyncDirResult{}, nil
				}
			},
			wantErr: "flush staged install of tool v1.0.0: commit not durable",
			wantIs:  errNotDurable,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("#!/bin/sh\necho tool v1.0.0\n"))
			}))
			defer srv.Close()
			cat := &Catalog{Entries: map[string]CatalogEntry{"tool": {Name: "tool", Source: "aqua:o/tool", Aqua: &AquaPackage{
				Type: aquaTypeHTTP, RepoOwner: "o", RepoName: "tool", URL: srv.URL + "/tool", Format: formatRaw,
				Files: []AquaFile{{Name: "tool"}},
			}}}}
			e := newTestEngine(t, cat)
			captureLogs(e)
			tc.fault(t, e)

			job, err := e.Add(t.Context(), &AddRequest{Name: "tool", Version: "v1.0.0"})
			if err != nil {
				t.Fatal(err)
			}
			final := waitJob(t, e, job.ID)
			if final.State != JobFailed || !strings.Contains(final.Error, tc.wantErr) {
				t.Fatalf("job = %+v, want a failure containing %q", final, tc.wantErr)
			}
			root := filepath.Dir(e.toolsDir)
			surfaces := map[string]string{
				"job error":  final.Error,
				"job output": strings.Join(final.OutputTail, "\n"),
				"last_error": mustState(t, e.store).Tools["tool"].LastError,
			}
			for where, text := range surfaces {
				if !strings.Contains(text, tc.wantErr) || strings.Contains(text, root) {
					t.Errorf("%s = %q, want %q and not the server path %s", where, text, tc.wantErr, root)
				}
			}
			cause := final.Err()
			if !errors.Is(cause, tc.wantIs) {
				t.Errorf("Job.Err = %v, want errors.Is %v", cause, tc.wantIs)
			}
			if pe, ok := errors.AsType[*fs.PathError](cause); ok {
				t.Errorf("Job.Err reaches the path error %v", pe)
			}
			if le, ok := errors.AsType[*os.LinkError](cause); ok {
				t.Errorf("Job.Err reaches the link error %v", le)
			}
		})
	}
}

// TestStateReadNamesARecordedBinByField pins that a state file whose recorded
// bin is not one path component is refused as unreadable, naming the field
// and its index, with the tool's key and the value out of the text.
func TestStateReadNamesARecordedBinByField(t *testing.T) {
	e := newTestEngine(t, nil)
	doc := `{"tools":{"MARKER":{"bins":["ok"],"pm_bins":["ok","MARKER/x"]}}}`
	if err := os.WriteFile(filepath.Join(e.configDir, stateFile), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := e.store.State()
	if !errors.Is(err, ErrStateUnreadable) || !strings.HasSuffix(err.Error(), ": tools[*].pm_bins[1] is not one path component") || strings.Contains(err.Error(), "MARKER") {
		t.Errorf("State = %v, want ErrStateUnreadable naming the field and index, no key or value", err)
	}
}

// TestWriteManifestRefusalNamesNoPath pins that a filesafe refusal of the
// manifest write keeps its class for errors.Is and its own text, while
// neither the text nor filesafe.FailedName reaches the file's path.
func TestWriteManifestRefusalNamesNoPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "elsewhere.json"), filepath.Join(dir, manifestFile)); err != nil {
		t.Fatal(err)
	}
	err := WriteManifest(dir, []byte(`{"version":2,"tools":{}}`))
	if !errors.Is(err, filesafe.ErrSymlinkTarget) || !strings.Contains(err.Error(), filesafe.ErrSymlinkTarget.Error()) {
		t.Fatalf("WriteManifest over a symlink = %v, want errors.Is filesafe.ErrSymlinkTarget and its text", err)
	}
	if strings.Contains(err.Error(), dir) {
		t.Errorf("error names the path: %q", err)
	}
	if name, ok := filesafe.FailedName(err); ok {
		t.Errorf("filesafe.FailedName reaches %q through %q", name, err)
	}
}
