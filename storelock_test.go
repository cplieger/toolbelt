package toolbelt

import (
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/toolbelt/v3/internal/heldlog"
)

// TestStore_LogsOnlyOnceItsLockIsFree: a log handler that calls Inventory
// when the store logs a write gets its answer at once: the store's lines,
// filesafe's among them, reach the logger only after the store lock is
// released. Not parallel: it replaces publishFile.
func TestStore_LogsOnlyOnceItsLockIsFree(t *testing.T) {
	const notDurable = "toolbelt: manifest write not durable"
	mutateManifest := func(s *store) error { return s.MutateManifest(func(*Manifest) error { return nil }) }
	cases := map[string]struct {
		write   func(s *store) error
		message string
		durable bool
	}{
		"manifest not durable":     {mutateManifest, notDurable, false},
		"filesafe on the manifest": {mutateManifest, privateFileWarning, true},
		"filesafe on the state": {func(s *store) error {
			return s.setToolStatus("tool", func(*ToolStatus) {})
		}, privateFileWarning, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newTestEngine(t, nil)
			swapBarriers(t, nil, nil, func(ctx context.Context, path string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
				res, err := filesafe.WriteFile(ctx, path, data, opts...)
				if err != nil {
					return res, err
				}
				// The same options on a group-readable file make filesafe warn on the logger they carry.
				replay := append(slices.Clone(opts), filesafe.WithMode(0o640))
				if _, err := filesafe.WriteFile(ctx, filepath.Join(t.TempDir(), "replay"), data, replay...); err != nil {
					return res, err
				}
				res.Durable = res.Durable && tc.durable
				return res, nil
			})
			inventory := make(chan error, 1)
			var got error
			var answered bool
			matched := 0
			e.store.log, e.store.gate = heldlog.New(slog.New(callOnLog(func(r slog.Record) {
				if r.Message != tc.message {
					return
				}
				if matched++; matched > 1 {
					return
				}
				go func() { _, err := e.Inventory(); inventory <- err }()
				got, answered = returnsWithin(inventory, 30*time.Second)
			})))
			if err := tc.write(e.store); err != nil {
				t.Fatalf("store write = %v", err)
			}
			if matched != 1 {
				t.Fatalf("the store logged %q %d times, want once", tc.message, matched)
			}
			if !answered {
				t.Error("Inventory from the log handler still waited on the store lock after 30s")
				got = within(t, "return of the handler's Inventory", inventory)
			}
			if got != nil {
				t.Errorf("Inventory from the log handler = %v, want nil", got)
			}
		})
	}
}
