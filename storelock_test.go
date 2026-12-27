package toolbelt

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/toolbelt/v3/internal/heldlog"
)

// TestStore_LogsOnlyOnceItsLockIsFree: a log handler that calls Inventory
// when the store logs a write gets its answer at once: the store's lines reach
// the logger only after the store lock is released. Not parallel: it replaces
// publishFile.
func TestStore_LogsOnlyOnceItsLockIsFree(t *testing.T) {
	const notDurable = "toolbelt: manifest write not durable"
	e := newTestEngine(t, nil)
	swapBarriers(t, nil, nil, func(ctx context.Context, path string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
		res, err := filesafe.WriteFile(ctx, path, data, opts...)
		res.Durable = false
		return res, err
	})
	inventory := make(chan error, 1)
	var got error
	var answered bool
	matched := 0
	e.store.log, e.store.gate = heldlog.New(slog.New(callOnLog(func(r slog.Record) {
		if r.Message != notDurable {
			return
		}
		if matched++; matched > 1 {
			return
		}
		go func() { _, err := e.Inventory(); inventory <- err }()
		got, answered = returnsWithin(inventory, 30*time.Second)
	})))
	if err := e.store.MutateManifest(func(*Manifest) error { return nil }); err != nil {
		t.Fatalf("store write = %v", err)
	}
	if matched != 1 {
		t.Fatalf("the store logged %q %d times, want once", notDurable, matched)
	}
	if !answered {
		t.Error("Inventory from the log handler still waited on the store lock after 30s")
		got = within(t, "return of the handler's Inventory", inventory)
	}
	if got != nil {
		t.Errorf("Inventory from the log handler = %v, want nil", got)
	}
}

// TestStore_WritesNothingItCouldNotRead pins the reader's size limit at both
// writes: the change is refused and the file stays as it was.
func TestStore_WritesNothingItCouldNotRead(t *testing.T) {
	e := newTestEngine(t, nil)
	addManual(t, e, "hello", nil)
	huge := strings.Repeat("x", 9<<20)
	if err := e.store.MutateManifest(func(m *Manifest) error {
		row := m.Tools["hello"]
		row.Description = huge
		m.Tools["hello"] = row
		return nil
	}); !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("a manifest over the limit = %.200v, want ErrManifestInvalid", err)
	}
	if err := e.store.setToolStatus("hello", func(s *ToolStatus) { s.LastError = huge }); err == nil {
		t.Error("a state over the limit was written")
	}
	inv, err := e.Inventory()
	if err != nil || len(inv.Tools) != 1 || !inv.Tools[0].Installed || inv.Tools[0].Description != "" {
		t.Errorf("Inventory after both refusals: %v, want the row as it was", err)
	}
}
