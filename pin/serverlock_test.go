package pin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cplieger/go/core/filesafe"
)

// A second server on the same folder waits, and leaves what the first is unpacking.
func TestTwoServers_AStartWaitsForTheOther(t *testing.T) {
	e := newFakeEnv(t)
	m := e.manager()
	unpacking := filepath.Join(m.versionsDir, stagePrefix+"other")
	if err := os.MkdirAll(unpacking, 0o755); err != nil {
		t.Fatal(err)
	}
	other, err := filesafe.TryLease(filepath.Join(m.versionsDir, lockFile))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := m.Ensure(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Ensure beside a server that works = %v, want it to wait until its context ends", err)
	}
	ctx, cancel = context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if ok, err := m.Rescan(ctx); ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Rescan beside a server that works = %t, %v, want it to wait until its context ends", ok, err)
	}
	if _, err := os.Stat(unpacking); err != nil {
		t.Errorf("what the other server unpacks: %v, want it untouched", err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure once the other is done = %v", err)
	}
	if ready, why := m.Ready(); !ready {
		t.Errorf("not ready: %v", why)
	}
	if _, err := os.Stat(unpacking); err == nil {
		t.Error("a left-over of an ended server is still there")
	}
}
