package toolbelt

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/go/httpclient/v2"
)

func TestGithubFileAt(t *testing.T) {
	for address, want := range map[string]githubFile{
		"https://github.com/cli/cli/releases/download/v2.1.0/gh_2.1.0_linux_amd64.tar.gz": {"cli/cli", "v2.1.0", "gh_2.1.0_linux_amd64.tar.gz"},
		"https://github.com/k/kustomize/releases/download/kustomize%2Fv5.8.3/k.tar.gz":    {"k/kustomize", "kustomize/v5.8.3", "k.tar.gz"},
		"https://github.com/k/kustomize/releases/download/kustomize/v5.8.3/k.tar.gz":      {"k/kustomize", "kustomize/v5.8.3", "k.tar.gz"},
		"https://github.com/o/r/releases/download/v1%2B2/a%20b.zip":                       {"o/r", "v1+2", "a b.zip"},
		"https://github.com/o/r/archive/refs/tags/v1.0.0.tar.gz":                          {},
		"https://github.com/o/r/releases/download/v1.0.0":                                 {},
		"https://github.com/o/r/releases/latest/download/x.zip/y":                         {},
		"https://gitlab.com/o/r/releases/download/v1.0.0/x.zip":                           {},
		"https://github.com.example.com/o/r/releases/download/v1.0.0/x.zip":               {},
		"http://github.com/o/r/releases/download/v1.0.0/x.zip":                            {},
	} {
		got, ok := githubFileAt(address)
		if ok != (want != githubFile{}) || ok && got != want {
			t.Errorf("githubFileAt(%s) = %+v, %v; want %+v", address, got, ok, want)
		}
	}
}

// TestVerifyArtifact_ByGitHubsDigest pins what stands in for a checksum that the
// definition does not name, and that nothing else changes without one.
func TestVerifyArtifact_ByGitHubsDigest(t *testing.T) {
	const file = "https://github.com/o/r/releases/download/v1.0.0/x"
	for name, tc := range map[string]struct {
		address, digest string
		fails           bool
		want, wantErr   string
		logged          string
		asked           int
	}{
		"it is the file":            {address: file, digest: sha256Of("bytes"), want: checksumVerified, asked: 1},
		"it is another file":        {address: file, digest: sha256Of("other"), wantErr: "GitHub states SHA-256 " + sha256Of("other")[7:], asked: 1},
		"GitHub has none":           {address: file, want: checksumUnverified, logged: "tools.artifact.unverified", asked: 1},
		"one of another kind":       {address: file, digest: "sha512:abcd", want: checksumUnverified, logged: "tools.artifact.unverified", asked: 1},
		"GitHub does not answer":    {address: file, fails: true, want: checksumUnverified, logged: "tools.artifact.unverified", asked: 1},
		"a file of somebody else's": {address: "https://dl.example.com/x", digest: sha256Of("bytes"), want: checksumUnverified, logged: "tools.artifact.unverified"},
	} {
		t.Run(name, func(t *testing.T) {
			asked := 0
			reader := &fakeForge{t: t, byTag: func(repo forgeapi.RepoRef, tag string) (forgeapi.Release, error) {
				asked++
				if repo.Selector != "o/r" || tag != "v1.0.0" {
					t.Errorf("asked for %s %s, want o/r v1.0.0", repo.Selector, tag)
				}
				if tc.fails {
					return forgeapi.Release{}, errors.New("no answer")
				}
				return forgeapi.Release{TagName: tag, Assets: []forgeapi.Asset{{Name: "y", Digest: sha256Of("y")}, {Name: "x", Digest: tc.digest}}}, nil
			}}
			dir, logs := t.TempDir(), &logCapture{}
			log := slog.New(logs)
			in := &installer{toolsDir: dir, output: func(string) {}, log: log, forges: forges{github: newForge(forgeapi.FamilyGitHub, reader, nil, log)}}
			artifact := filepath.Join(dir, "artifact")
			if err := os.WriteFile(artifact, []byte("bytes"), 0o600); err != nil {
				t.Fatal(err)
			}
			spec := &InstallSpec{URL: tc.address}
			got, err := in.verifyArtifact(t.Context(), "tool", "v1.0.0", downloaded{data: openArtifact(t, artifact), asset: "x"}, spec)
			if got != tc.want || (err != nil) != (tc.wantErr != "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("verifyArtifact = %q, %v; want %q, %q", got, err, tc.want, tc.wantErr)
			}
			if asked != tc.asked {
				t.Errorf("GitHub was asked %d times, want %d", asked, tc.asked)
			}
			if logs.has("WARN", "tools.artifact.unverified", "tool=tool") != (tc.logged != "") {
				t.Errorf("the warning is there: %v, want %v", tc.logged == "", tc.logged != "")
			}
		})
	}
}

// A release the install has read already is not asked for again, so the answer it
// gave decides.
func TestInstallRelease_TheListHoldsTheDigest(t *testing.T) {
	file := "r_linux_" + runtime.GOARCH + ".tar.gz"
	archive := tarGz(t, map[string]string{"r": "#!/bin/sh\necho ok\n"})
	for name, tc := range map[string]struct{ digest, want string }{
		"the file":     {sha256Of(string(archive)), ""},
		"another file": {sha256Of("other"), "GitHub states SHA-256"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
			asked := 0
			reader := &fakeForge{t: t, byTag: func(_ forgeapi.RepoRef, tag string) (forgeapi.Release, error) {
				if asked++; asked > 1 {
					return forgeapi.Release{}, errors.New("no answer")
				}
				return forgeapi.Release{TagName: tag, Assets: []forgeapi.Asset{{Name: file, Digest: tc.digest}}}, nil
			}}
			e := newTestEngineClient(t, nil, srv.Client(), nil)
			e.inst.forges.github = newForge(forgeapi.FamilyGitHub, reader, nil, slog.New(slog.DiscardHandler))
			_, checksum, err := e.inst.installRelease(t.Context(), "r", "github/o/r", "v1.0.0", nil)
			if tc.want == "" && (err != nil || checksum != checksumVerified) || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) || asked != 1 {
				t.Errorf("installRelease = %q, %v after %d questions; want %q after one", checksum, err, asked, tc.want)
			}
		})
	}
}

func TestMissingFileNamesWhatTheReleaseLacks(t *testing.T) {
	const file = "https://github.com/o/r/releases/download/tool-v2/tool-linux-musl.tar.gz"
	answer := func(code int) error {
		return requestError("download", &httpclient.StatusError{Code: code})
	}
	for name, tc := range map[string]struct {
		address string
		want    string
		code    int
	}{
		"a file the release lacks": {file, "download: GitHub has no file tool-linux-musl.tar.gz in release tool-v2 (HTTP 404); the version or the file's name may be wrong", http.StatusNotFound},
		"an odd name":              {"https://github.com/o/r/releases/download/v2/a%0Ab", "download: GitHub has no file a b in release v2 (HTTP 404); the version or the file's name may be wrong", http.StatusNotFound},
		"another failure":          {file, "download: HTTP 503. The server is not available at the moment", http.StatusServiceUnavailable},
		"another host":             {"https://dl.example.com/s3cret/tool.tar.gz", "download: HTTP 404. The server does not have what was asked for", http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			got := missingFile(tc.address, answer(tc.code))
			se, ok := errors.AsType[*httpclient.StatusError](got)
			if got.Error() != tc.want || !ok || se.Code != tc.code {
				t.Errorf("missingFile = %q (status %v), want %q", got, se, tc.want)
			}
		})
	}
}
