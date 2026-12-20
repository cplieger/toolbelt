package toolbelt

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// TestGitHubTokenProviderErrorIsNotEchoed keeps a credential provider's own
// text out of every place the failure reaches, while errors.Is and errors.As
// still find the provider's error.
func TestGitHubTokenProviderErrorIsNotEchoed(t *testing.T) {
	const marker = "MARKER-vault/team/gh"
	srv, _ := githubFixture(t)
	errSource := &tokenSourceError{reason: "credential lookup failed for " + marker}
	logs := &lockedBuffer{}
	e := engineAgainst(t, srv, &Config{
		GitHubToken: func(context.Context) (string, error) { return "", errSource },
		Logger:      slog.New(slog.NewJSONHandler(logs, nil)),
	})

	_, addErr := e.Add(t.Context(), &AddRequest{Name: "r", Source: "release:github/o/r"})
	jv, err := e.Add(t.Context(), &AddRequest{Name: "s", Source: "release:github/o/r", Version: "v1.0.0"})
	if err != nil {
		t.Fatalf("Add(s, release:github/o/r@v1.0.0) = %v", err)
	}
	final := waitJob(t, e, jv.ID)
	deliverEveryView(e)
	if final.State != JobFailed {
		t.Fatalf("install job state = %q, want %q", final.State, JobFailed)
	}
	for what, err := range map[string]error{"Add": addErr, "job": final.Err()} {
		var got *tokenSourceError
		if !errors.Is(err, errSource) || !errors.As(err, &got) {
			t.Errorf("%s error = %v, want errors.Is and errors.As to reach the provider's error", what, err)
		}
		if err == nil || strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), "github token provider failed") {
			t.Errorf("%s error = %v, want the fixed provider text and no part of the provider's", what, err)
		}
	}
	if strings.Contains(final.Error, marker) || strings.Contains(logs.String(), marker) {
		t.Errorf("job error %q or log carries the provider's text:\n%s", final.Error, logs.String())
	}
}

// TestCatalogRefreshKeepsTheRateLimit keeps a rate-limited refresh's
// *GitHubRateLimitError reachable, so the failed job carries error_code and
// rate_limit, while its text and the recorded error omit the catalog URL.
func TestCatalogRefreshKeepsTheRateLimit(t *testing.T) {
	const marker = "MARKER-sig"
	reset := time.Date(2026, 10, 5, 9, 30, 0, 0, time.UTC)
	dir := t.TempDir()
	e := newRefreshEngine(t, &Config{
		ConfigDir: dir, CatalogPath: writeBaked(t, dir, bigCatalog("old-marker", "0")),
		Refresh: &CatalogRefresh{URL: "https://api.github.com/repos/o/" + marker + "/contents/catalog.json?sig=" + marker},
	})
	e.client = githubTestClient(primaryLimitServer(t, reset), nil)

	final := refreshAndWait(t, e)
	assertRateLimitedJob(t, "refresh", final, reset)
	if last := e.CatalogInfo().LastError; strings.Contains(final.Error, marker) || strings.Contains(last, marker) || last == "" {
		t.Errorf("job error %q, recorded error %q: want both set and neither carrying the URL", final.Error, last)
	}
}
