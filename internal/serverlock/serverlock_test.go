package serverlock

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	here, there := New(slog.New(slog.DiscardHandler), path), New(slog.New(slog.DiscardHandler), path)
	release, ok := here.Try()
	if !ok {
		t.Fatal("Try on a free lock = false")
	}
	if _, ok := there.Try(); ok {
		t.Error("Try beside a server that has it = true")
	}
	ctx, cancel := context.WithCancel(t.Context())
	waited := 0
	if release, err := there.Acquire(ctx, func() { waited++; cancel() }); release != nil || !errors.Is(err, context.Canceled) || waited != 1 {
		t.Errorf("Acquire = %t, %v after %d calls of waiting, want context.Canceled after one", release != nil, err, waited)
	}
	release2, err := there.Acquire(t.Context(), release)
	if err != nil {
		t.Fatalf("Acquire once the other lets go = %v", err)
	}
	release2()
	if release, ok = here.Try(); !ok {
		t.Fatal("Try after both let go = false")
	}
	release()
}

func TestLock_AFileThatCannotBeLockedIsOneWarning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	l := New(slog.New(slog.NewTextHandler(&log, nil)), path)
	for range 2 {
		release, err := l.Acquire(t.Context(), func() { t.Error("it waits for nobody") })
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	if got := log.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "file=x.lock") || strings.Contains(got, filepath.Dir(path)) {
		t.Errorf("log = %q, want one line that names the file and no path", got)
	}
}

func TestLock_CleanUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	here, there := New(slog.New(slog.DiscardHandler), path), New(slog.New(slog.DiscardHandler), path)
	cleaned := 0
	clean := func() { cleaned++ }
	release, _ := there.Try()
	if here.CleanUp(clean); cleaned != 0 {
		t.Error("it cleaned up beside a server that works")
	}
	release()
	if here.CleanUp(clean); cleaned != 1 {
		t.Error("it did not clean up alone")
	}
	if _, ok := there.Try(); !ok {
		t.Error("the lock is still held after CleanUp")
	}
}
