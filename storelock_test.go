package toolbelt

import (
	"context"
	"log/slog"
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
