package toolbelt

import (
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// TestURLDerivedMemberPathIsNotEchoed keeps a member path rendered from the
// artifact URL's file name out of the error: it names the file's index and
// the operation.
func TestURLDerivedMemberPathIsNotEchoed(t *testing.T) {
	const marker = "MARKER-sig"
	for name, src := range map[string]string{
		"whole name":     "{{.AssetWithoutExt}}/tool",
		"truncated name": `{{printf "%.6s" .Asset}}/bin/x`,
		"whole struct":   `{{printf "%v" .}}/tool`,
	} {
		t.Run(name, func(t *testing.T) {
			p := &AquaPackage{
				Type: aquaTypeHTTP, RepoName: "tool",
				URL:   "https://h.invalid/" + marker + ".tar.gz",
				Files: []AquaFile{{Name: "tool", Src: src}},
			}
			spec, err := p.resolveSpecFor("1.0.0", goarchAMD64)
			if err != nil {
				t.Fatalf("resolveSpecFor: %v", err)
			}
			in := &installer{toolsDir: t.TempDir(), output: func(string) {}}
			_, err = in.resolveDeclaredFiles(t.TempDir(), spec)
			if err == nil || strings.Contains(err.Error(), "MARKER") || err.Error() != "declared file files[0] missing after extract" {
				t.Errorf("resolveDeclaredFiles = %v, want files[0] and the operation only", err)
			}
			if !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("resolveDeclaredFiles = %v, want the cause kept for errors.Is", err)
			}
		})
	}
}

// TestCatalogMemberPathIsSanitizedWithCauseKept shows an ordinary catalog
// member path through textsafe, on a resolve failure and a link failure, with
// the cause kept for errors.Is.
func TestCatalogMemberPathIsSanitizedWithCauseKept(t *testing.T) {
	const bidi = "\u202e"
	t.Run("missing", func(t *testing.T) {
		in := &installer{toolsDir: t.TempDir(), output: func(string) {}}
		_, err := in.resolveDeclaredFiles(t.TempDir(), &InstallSpec{Files: []AquaFile{{Name: "tool", Src: "a" + bidi + "b/tool"}}})
		if err == nil || strings.Contains(err.Error(), bidi) || !strings.Contains(err.Error(), "missing after extract") {
			t.Errorf("resolveDeclaredFiles = %v, want the path sanitized and the operation named", err)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("resolveDeclaredFiles = %v, want the cause kept for errors.Is", err)
		}
	})
	t.Run("link", func(t *testing.T) {
		in := &installer{toolsDir: t.TempDir(), output: func(string) {}}
		tree := t.TempDir()
		src := "a" + bidi + "b"
		if err := os.WriteFile(filepath.Join(tree, src), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		bins, err := in.resolveDeclaredFiles(tree, &InstallSpec{Files: []AquaFile{{Name: "tool", Src: src}}})
		if err != nil {
			t.Fatalf("resolveDeclaredFiles: %v", err)
		}
		if err := os.WriteFile(in.binDir(), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = in.linkDeclaredBins(tree, bins)
		if err == nil || strings.Contains(err.Error(), bidi) || !strings.Contains(err.Error(), "could not be linked") {
			t.Errorf("linkDeclaredBins = %v, want the path sanitized and the operation named", err)
		}
		if errors.Unwrap(err) == nil {
			t.Errorf("linkDeclaredBins = %v, want the cause kept", err)
		}
	})
}

// TestArtifactBodyErrorIsClassified renders a transfer failure inside the
// artifact body as fixed text, since the transport's message can quote the
// server's bytes, and keeps a local write failure distinguishable.
func TestArtifactBodyErrorIsClassified(t *testing.T) {
	const marker = "MARKER-trailer"
	t.Run("transfer", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\n" + marker + "\r\n\r\n")
			_ = buf.Flush()
		}))
		t.Cleanup(srv.Close)
		in := &installer{toolsDir: t.TempDir(), client: srv.Client(), output: func(string) {}}
		err := in.downloadOnce(t.Context(), weburl.New(srv.URL+"/tool.raw"), filepath.Join(t.TempDir(), "artifact"))
		if err == nil || strings.Contains(err.Error(), marker) || !strings.HasPrefix(err.Error(), "read artifact") {
			t.Errorf("downloadOnce = %v, want the read classified without the server's bytes", err)
		}
	})
	t.Run("local write", func(t *testing.T) {
		if _, err := os.Stat("/dev/full"); err != nil {
			t.Skip("no /dev/full")
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("payload"))
		}))
		t.Cleanup(srv.Close)
		in := &installer{toolsDir: t.TempDir(), client: srv.Client(), output: func(string) {}}
		err := in.downloadOnce(t.Context(), weburl.New(srv.URL+"/tool.raw"), "/dev/full")
		if err == nil || !strings.HasPrefix(err.Error(), "write artifact: ") || !errors.Is(err, syscall.ENOSPC) {
			t.Errorf("downloadOnce = %v, want a write artifact error over ENOSPC", err)
		}
	})
}

// TestNestedReaderURLErrorStaysOutOfTextAndLogs keeps a forge reader's own
// *url.Error out of the engine error's text, the default logger and the
// engine's logger, while errors.As still reaches it and the DNS error under it.
func TestNestedReaderURLErrorStaysOutOfTextAndLogs(t *testing.T) {
	const marker = "MARKER-vault.invalid"
	readErr := &url.Error{Op: "Get", URL: "https://" + marker + "/token", Err: &net.DNSError{Name: marker, Err: "no such host", IsNotFound: true}}
	defaultLogs, engineLogs := &lockedBuffer{}, &lockedBuffer{}
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(defaultLogs, &slog.HandlerOptions{Level: slog.LevelDebug})))

	dir := t.TempDir()
	e, err := New(&Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"),
		GitHub: failingForge(t, readErr),
		Logger: slog.New(slog.NewJSONHandler(engineLogs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	_, err = e.Add(t.Context(), &AddRequest{Name: "r", Source: "release:github/o/r"})

	var ue *url.Error
	var de *net.DNSError
	if !errors.Is(err, readErr) || !errors.As(err, &ue) || !errors.As(err, &de) {
		t.Errorf("Add = %v, want errors.Is and errors.As to reach the reader's *url.Error and *net.DNSError", err)
	}
	if err == nil || strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), "GitHub read failed") {
		t.Errorf("Add = %v, want the fixed reader text", err)
	}
	if strings.Contains(defaultLogs.String(), marker) || strings.Contains(engineLogs.String(), marker) {
		t.Errorf("a log carries the reader's text:\ndefault: %s\nengine: %s", defaultLogs.String(), engineLogs.String())
	}
}

// TestPlatformOverrideTemplateErrorNamesItsPath names the platform override
// whose template fails, at the root and under a version override, both when
// the catalog is checked and when the winning override is resolved.
func TestPlatformOverrideTemplateErrorNamesItsPath(t *testing.T) {
	root := &AquaPackage{
		Type: aquaTypeHTTP, RepoName: "tool", URL: "https://h.invalid/a.zip",
		Overrides: []AquaOverride{{GOOS: "darwin"}, {GOOS: "linux", URL: "{{"}},
	}
	nested := &AquaPackage{
		Type: aquaTypeHTTP, RepoName: "tool", URL: "https://h.invalid/a.zip", VersionConstr: "false",
		VersionOverrides: []AquaVersionOverride{{
			VersionConstr: "true",
			Overrides:     []AquaOverride{{GOOS: "linux", URL: "{{"}},
		}},
	}
	for name, tc := range map[string]struct {
		p    *AquaPackage
		want string
	}{
		"root":   {root, "aqua: overrides[1].url template does not parse"},
		"nested": {nested, "aqua: version_overrides[0].overrides[0].url template does not parse"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := tc.p.CheckTemplates(); err == nil || err.Error() != tc.want {
				t.Errorf("CheckTemplates = %v, want %q", err, tc.want)
			}
			if _, err := tc.p.resolveSpecFor("1.0.0", goarchAMD64); err == nil || err.Error() != tc.want {
				t.Errorf("resolveSpecFor = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestTrustedUIDIsNotEchoed names a refused uid by its index.
func TestTrustedUIDIsNotEchoed(t *testing.T) {
	root := t.TempDir()
	_, err := New(&Config{ConfigDir: filepath.Join(root, "c"), ToolsDir: filepath.Join(root, "t"), TrustedUIDs: []int{0, -98765}})
	if err == nil || strings.Contains(err.Error(), "98765") || !strings.Contains(err.Error(), "TrustedUIDs[1]") {
		t.Errorf("New = %v, want TrustedUIDs[1] refused without its value", err)
	}
}
