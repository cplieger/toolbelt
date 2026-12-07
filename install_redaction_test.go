package toolbelt

import (
	"crypto/sha256"
	"encoding/hex"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// TestArtifactInstallOmitsTheURL pins that an artifact install never shows
// the artifact or checksum URL past its host, nor a checksum file's text
// that is not a digest: a marker in the userinfo, the path, the query and
// the checksum body stays out of the job output, both loggers and the job
// error on every path, while the checksum list still matches on the asset's
// basename.
func TestArtifactInstallOmitsTheURL(t *testing.T) {
	markers := []string{"userinfoMarker", "pathMarker", "queryMarker", "bodyMarker"}
	payload := "#!/bin/sh\necho tool\n"
	sum := sha256.Sum256([]byte(payload))
	digest := hex.EncodeToString(sum[:])

	cases := []struct {
		name         string
		checksum     string // checksum file body; "" answers 404
		fileFormat   string
		pattern      *AquaChecksumPattern
		failFirst    bool // the first artifact request answers 503
		artifactCode int  // non-zero: every artifact request answers it
		policy       bool // the engine's SSRF-checked client refuses the loopback host
		wantErr      string
		wantState    string
	}{
		{name: "success", checksum: digest + "  tool.raw\n", wantState: checksumVerified},
		{name: "retry", checksum: digest + "  tool.raw\n", failFirst: true, wantState: checksumVerified},
		{name: "download status", artifactCode: http.StatusNotFound, wantErr: "download: HTTP 404"},
		{name: "policy refusal", policy: true, wantErr: "download refused"},
		{name: "checksum fetch fails", wantErr: "fetch checksum: HTTP 404"},
		{name: "checksum entry missing", checksum: digest + "  other.raw\n", wantErr: "checksum file has no sha256 digest for the artifact"},
		{
			name: "raw checksum file holding a page", checksum: "<html>\x1b[31mbodyMarker\n" + digest + "  tool.raw\n",
			fileFormat: checksumFormatRaw, wantErr: "checksum file has no sha256 digest for the artifact",
		},
		{
			name: "regexp capture that is not a digest", checksum: "bodyMarker \x1b[31m tool.raw\n",
			fileFormat: checksumFormatRegexp, pattern: &AquaChecksumPattern{Checksum: `^(.*) tool\.raw$`},
			wantErr: "checksum file has no sha256 digest for the artifact",
		},
		{name: "checksum mismatch", checksum: strings.Repeat("0", 64) + "  tool.raw\n", wantErr: "checksum mismatch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var artifactHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/sums.txt") {
					if tc.checksum == "" {
						http.NotFound(w, r)
						return
					}
					_, _ = w.Write([]byte(tc.checksum))
					return
				}
				n := artifactHits.Add(1)
				switch {
				case tc.artifactCode != 0:
					w.WriteHeader(tc.artifactCode)
				case tc.failFirst && n == 1:
					w.WriteHeader(http.StatusServiceUnavailable)
				default:
					_, _ = w.Write([]byte(payload))
				}
			}))
			defer srv.Close()

			base := strings.Replace(srv.URL, "://", "://u:userinfoMarker@", 1) + "/pathMarker"
			aq := &AquaPackage{
				Type: aquaTypeHTTP, RepoOwner: "o", RepoName: "tool",
				URL:    base + "/tool.raw?sig=queryMarker",
				Format: formatRaw,
				Files:  []AquaFile{{Name: "tool"}},
				Checksum: &AquaChecksum{
					Type: aquaTypeHTTP, URL: base + "/sums.txt?sig=queryMarker", Algorithm: "sha256",
					FileFormat: tc.fileFormat, Pattern: tc.pattern,
				},
			}
			cat := &Catalog{Entries: map[string]CatalogEntry{
				"tool": {Name: "tool", Source: "aqua:o/tool", Aqua: aq},
			}}
			client := http.DefaultClient
			if tc.policy {
				client = newEngineClient(nil)
			}
			e := newTestEngineClient(t, cat, client, nil)
			engineLogs := captureLogs(e)
			defaultLogs := &logCapture{}
			prev, prevWriter, prevFlags := slog.Default(), log.Writer(), log.Flags()
			slog.SetDefault(slog.New(defaultLogs))
			t.Cleanup(func() {
				slog.SetDefault(prev)
				log.SetOutput(prevWriter)
				log.SetFlags(prevFlags)
			})

			job, err := e.Add(t.Context(), &AddRequest{Name: "tool", Version: "v1.0.0"})
			if err != nil {
				t.Fatal(err)
			}
			final := waitJob(t, e, job.ID)

			if tc.wantErr != "" {
				if final.State != JobFailed || !strings.Contains(final.Error, tc.wantErr) {
					t.Errorf("job = %+v, want a failure containing %q", final, tc.wantErr)
				}
			} else {
				if final.State != JobDone {
					t.Errorf("job = %+v, want done", final)
				}
				if got := mustState(t, e.store).Tools["tool"].Checksum; got != tc.wantState {
					t.Errorf("state checksum = %q, want %q", got, tc.wantState)
				}
			}
			if tc.failFirst && artifactHits.Load() != 2 {
				t.Errorf("artifact requests = %d, want 2 (one retry)", artifactHits.Load())
			}
			surfaces := map[string]string{
				"job error":      final.Error,
				"job output":     strings.Join(final.OutputTail, "\n"),
				"engine logger":  strings.Join(engineLogs.lines, "\n"),
				"default logger": strings.Join(defaultLogs.lines, "\n"),
			}
			for where, text := range surfaces {
				for _, m := range markers {
					if strings.Contains(text, m) {
						t.Errorf("%s carries %s:\n%s", where, m, text)
					}
				}
			}
		})
	}
}
