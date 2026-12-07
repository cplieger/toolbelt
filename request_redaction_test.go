package toolbelt

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// requestMarkers sit in markedURL's userinfo, path, query key and query value.
var requestMarkers = []string{"userMarker", "pathMarker", "keyMarker", "valueMarker"}

// markedOrigin is the only part of markedURL a log line may carry.
const markedOrigin = "url=https://tools.example"

func markedURL(file string) string {
	return "https://u:userMarker@tools.example/pathMarker/" + file + "?keyMarker=valueMarker"
}

// slowResponse passes httpclient v2's fixed 10s "slow upstream response"
// threshold (logSlowUpstream in loop.go), which has no option or test hook.
const slowResponse = 11 * time.Second

type answer int

const (
	_ answer = iota // the zero value answers 200 at once
	answerNotFound
	answerServerError // on every attempt, so the retries run out
	answerSlowly      // 200 after slowResponse
)

// answerWith writes body under a, sleeping first for answerSlowly.
func answerWith(w http.ResponseWriter, a answer, body []byte) {
	switch a {
	case answerNotFound:
		w.WriteHeader(http.StatusNotFound)
	case answerServerError:
		w.WriteHeader(http.StatusInternalServerError)
	case answerSlowly:
		time.Sleep(slowResponse)
		_, _ = w.Write(body)
	default:
		_, _ = w.Write(body)
	}
}

// handlerTransport serves every request in memory, so inside a synctest
// bubble the slow answer and the retry backoff cost no wall time. Like
// http.Transport, it sets the response's Request.
type handlerTransport http.HandlerFunc

func (h handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	h(rec, r)
	res := rec.Result()
	res.Request = r
	return res, nil
}

// captureDefaultLog points the default slog logger, and the log package it
// drives, at a capture handler until t ends.
func captureDefaultLog(t *testing.T) *logCapture {
	t.Helper()
	c := &logCapture{}
	prev, prevWriter, prevFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(c))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(prevWriter)
		log.SetFlags(prevFlags)
	})
	return c
}

// assertNoRequestMarker fails when a surface carries a markedURL marker, and
// when a wanted log line, every part on one line, is missing.
func assertNoRequestMarker(t *testing.T, logs *logCapture, wantLines [][]string, surfaces map[string]string) {
	t.Helper()
	surfaces["default logger"] = strings.Join(logs.lines, "\n")
	for _, m := range requestMarkers {
		assertNoMarker(t, m, surfaces)
	}
	for _, parts := range wantLines {
		if !logs.has(parts...) {
			t.Errorf("no log line carries %q:\n%s", parts, surfaces["default logger"])
		}
	}
}

// TestCatalogRefreshRendersOnlyTheOrigin pins that a refresh against a URL
// with a marker in its userinfo, path, query key and query value keeps every
// marker out of the job, the catalog state and the default logger, on a 404,
// on a 500 until the retries run out and on a slow 200, while the retry,
// exhaustion and slow lines still name the origin and the operation.
func TestCatalogRefreshRendersOnlyTheOrigin(t *testing.T) {
	body := catalogJSON(t, bigCatalog("fresh", "2030-01-01T00:00:00Z"))
	retried := [][]string{
		{"http request failed, will retry", "operation=catalog refresh", markedOrigin},
		{"http retries exhausted", "operation=catalog refresh", markedOrigin},
	}
	cases := map[string]struct {
		wantErr   string
		wantLines [][]string
		answer    answer
	}{
		"not found":                    {answer: answerNotFound, wantErr: "fetch catalog: HTTP 404"},
		"server error until exhausted": {answer: answerServerError, wantErr: "fetch catalog: HTTP 500", wantLines: retried},
		"slow response": {answer: answerSlowly, wantLines: [][]string{
			{"slow upstream response", "operation=catalog refresh", markedOrigin},
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureDefaultLog(t)
				dir := t.TempDir()
				e := newRefreshEngine(t, &Config{
					ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"),
					CatalogPath: writeBaked(t, dir, bigCatalog("old", "0")),
					Refresh:     &CatalogRefresh{URL: markedURL("catalog.json")},
				})
				e.client = &http.Client{Transport: handlerTransport(func(w http.ResponseWriter, _ *http.Request) {
					answerWith(w, tc.answer, body)
				})}

				final := refreshAndWait(t, e)
				if tc.wantErr == "" && final.State != JobDone {
					t.Errorf("job = %+v, want done", final)
				}
				if tc.wantErr != "" && (final.State != JobFailed || !strings.Contains(final.Error, tc.wantErr)) {
					t.Errorf("job = %+v, want a failure containing %q", final, tc.wantErr)
				}
				assertNoRequestMarker(t, logs, tc.wantLines, map[string]string{
					"job error":        final.Error,
					"job output":       strings.Join(final.OutputTail, "\n"),
					"catalog last err": e.CatalogInfo().LastError,
				})
			})
		})
	}
}

// TestArtifactDownloadRendersOnlyTheOrigin pins the same for an artifact
// install, the fault on the artifact (httpclient.Do) or on its checksum file
// (httpclient.GetBytes). Only GetBytes times a response, so the slow case is
// the checksum's.
func TestArtifactDownloadRendersOnlyTheOrigin(t *testing.T) {
	payload := []byte("#!/bin/sh\necho tool\n")
	sum := sha256.Sum256(payload)
	sums := []byte(hex.EncodeToString(sum[:]) + "  tool.raw\n")
	checksumRetried := [][]string{
		{"http request failed, will retry", "operation=checksum download", markedOrigin},
		{"http retries exhausted", "operation=checksum download", markedOrigin},
	}
	cases := map[string]struct {
		wantErr            string
		wantLines          [][]string
		artifact, checksum answer
	}{
		"artifact not found": {artifact: answerNotFound, wantErr: "download: HTTP 404"},
		"artifact server error until exhausted": {artifact: answerServerError, wantErr: "download: HTTP 500", wantLines: [][]string{
			{"httpclient: request failed, retrying", "operation=artifact download"},
			{"httpclient: retries exhausted", "operation=artifact download"},
		}},
		"checksum not found":                    {checksum: answerNotFound, wantErr: "fetch checksum: HTTP 404"},
		"checksum server error until exhausted": {checksum: answerServerError, wantErr: "fetch checksum: HTTP 500", wantLines: checksumRetried},
		"checksum slow response": {checksum: answerSlowly, wantLines: [][]string{
			{"slow upstream response", "operation=checksum download", markedOrigin},
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureDefaultLog(t)
				client := &http.Client{Transport: handlerTransport(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/sums.txt") {
						answerWith(w, tc.checksum, sums)
						return
					}
					answerWith(w, tc.artifact, payload)
				})}
				cat := &Catalog{Entries: map[string]CatalogEntry{"tool": {Name: "tool", Source: "aqua:o/tool", Aqua: &AquaPackage{
					Type: aquaTypeHTTP, RepoOwner: "o", RepoName: "tool",
					URL: markedURL("tool.raw"), Format: formatRaw, Files: []AquaFile{{Name: "tool"}},
					Checksum: &AquaChecksum{Type: aquaTypeHTTP, URL: markedURL("sums.txt"), Algorithm: "sha256"},
				}}}}
				e := newTestEngineClient(t, cat, client, nil)

				job, err := e.Add(t.Context(), &AddRequest{Name: "tool", Version: "v1.0.0"})
				if err != nil {
					t.Fatal(err)
				}
				final := waitJob(t, e, job.ID)
				if tc.wantErr == "" && final.State != JobDone {
					t.Errorf("job = %+v, want done", final)
				}
				if tc.wantErr != "" && (final.State != JobFailed || !strings.Contains(final.Error, tc.wantErr)) {
					t.Errorf("job = %+v, want a failure containing %q", final, tc.wantErr)
				}
				assertNoRequestMarker(t, logs, tc.wantLines, map[string]string{
					"job error":  final.Error,
					"job output": strings.Join(final.OutputTail, "\n"),
				})
			})
		})
	}
}

// TestArtifactTransportFailureDropsTheURLError pins that a transport failure,
// which net/http reports as a *url.Error quoting the URL, keeps every marker
// out of the default logger and leaves no *url.Error for a caller that
// unwraps the download's error, while the retry and exhaustion lines keep the
// fixed text.
func TestArtifactTransportFailureDropsTheURLError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureDefaultLog(t)
		in := &installer{output: func(string) {}, client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: syscall.ECONNREFUSED}
		})}}

		err := in.download(t.Context(), weburl.New(markedURL("tool.raw")), filepath.Join(t.TempDir(), "tool.raw"))
		if err == nil {
			t.Fatal("download = nil, want a transport failure")
		}
		if ue, ok := errors.AsType[*url.Error](err); ok {
			t.Errorf("download error unwraps to *url.Error %q", ue.URL)
		}
		assertNoRequestMarker(t, logs, [][]string{
			{"httpclient: request failed, retrying", "operation=artifact download", "error=download failed: refused"},
			{"httpclient: retries exhausted", "operation=artifact download", "error=download failed: refused"},
		}, map[string]string{"download error": err.Error()})
	})
}

// TestRequestLinesGoToTheEngineLogger pins that the engine, the installer and
// the version resolver hand their logger to httpclient, so a request's
// exhaustion line reaches Config.Logger and not the default logger.
func TestRequestLinesGoToTheEngineLogger(t *testing.T) {
	failing := &http.Client{Transport: handlerTransport(func(w http.ResponseWriter, _ *http.Request) {
		answerWith(w, answerServerError, nil)
	})}
	cases := map[string]struct {
		run       func(t *testing.T, log *slog.Logger)
		operation string
	}{
		"catalog refresh": {operation: "catalog refresh", run: func(t *testing.T, log *slog.Logger) {
			dir := t.TempDir()
			e := newRefreshEngine(t, &Config{
				ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"),
				CatalogPath: writeBaked(t, dir, bigCatalog("old", "0")),
				Refresh:     &CatalogRefresh{URL: markedURL("catalog.json")},
				Logger:      log,
			})
			e.client = failing
			refreshAndWait(t, e)
		}},
		"artifact download": {operation: "artifact download", run: func(t *testing.T, log *slog.Logger) {
			in := &installer{client: failing, log: log, output: func(string) {}}
			_ = in.download(t.Context(), weburl.New(markedURL("tool.raw")), filepath.Join(t.TempDir(), "tool.raw"))
		}},
		"version lookup": {operation: "registry lookup", run: func(t *testing.T, log *slog.Logger) {
			var doc struct{}
			_ = newVersionResolver(failing, nil, log).getJSON(t.Context(), labelRegistry, weburl.New(markedURL("latest")), &doc)
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				defaults := captureDefaultLog(t)
				engine := &logCapture{}
				tc.run(t, slog.New(engine))
				if !engine.has("retries exhausted", "operation="+tc.operation) {
					t.Errorf("engine logger has no exhaustion line:\n%s", strings.Join(engine.lines, "\n"))
				}
				if defaults.has("retries exhausted") {
					t.Errorf("default logger has the exhaustion line:\n%s", strings.Join(defaults.lines, "\n"))
				}
			})
		})
	}
}
