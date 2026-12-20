package toolbelt

import (
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

// readerError is an app reader's own failure, whose text can name the
// credential or its store.
type readerError struct{ reason string }

func (e *readerError) Error() string { return "forge reader: " + e.reason }

// TestForgeReaderErrorIsNotEchoed keeps an app reader's own text out of every
// place the failure reaches, while errors.Is and errors.As still find the
// reader's error.
func TestForgeReaderErrorIsNotEchoed(t *testing.T) {
	const marker = "MARKER-vault/team/gh"
	errSource := &readerError{reason: "credential lookup failed for " + marker}
	logs := &lockedBuffer{}
	dir := t.TempDir()
	e, err := New(&Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"),
		GitHub: failingForge(t, errSource),
		Logger: slog.New(slog.NewJSONHandler(logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })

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
		var got *readerError
		if !errors.Is(err, errSource) || !errors.As(err, &got) {
			t.Errorf("%s error = %v, want errors.Is and errors.As to reach the reader's error", what, err)
		}
		if err == nil || strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), "GitHub read failed") {
			t.Errorf("%s error = %v, want the fixed reader text and no part of the reader's", what, err)
		}
	}
	if strings.Contains(final.Error, marker) || strings.Contains(logs.String(), marker) {
		t.Errorf("job error %q or log carries the reader's text:\n%s", final.Error, logs.String())
	}
}
