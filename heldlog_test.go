package toolbelt

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/cplieger/go/filesafe"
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
			e.store.log = slog.New(callOnLog(func(r slog.Record) {
				if r.Message != tc.message {
					return
				}
				if matched++; matched > 1 {
					return
				}
				go func() { _, err := e.Inventory(); inventory <- err }()
				got, answered = returnsWithin(inventory, 30*time.Second)
			}))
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

// TestHeldLog_ReplaysRecordsAsLogged: held records reach the logger in the
// order they were logged, with the attrs and groups their logger added, and
// the logger's level judges each one when it is replayed.
func TestHeldLog_ReplaysRecordsAsLogged(t *testing.T) {
	held := &heldLog{}
	l := slog.New(&heldHandler{log: held})
	l.With("a", 1).WithGroup("g").Info("first", "b", 2)
	l.Debug("below the level")
	l.WithGroup("").Warn("second")
	var out bytes.Buffer
	held.replay(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})))
	if want := "level=INFO msg=first a=1 g.b=2\nlevel=WARN msg=second\n"; out.String() != want {
		t.Errorf("replayed lines = %q, want %q", out.String(), want)
	}
}

type ctxKey struct{}

// scribble is a destination handler that writes over the attrs WithAttrs
// hands it, as the slog.Handler contract lets it, and records each record's
// context value and attrs.
type scribble struct {
	got   *[]string
	attrs []slog.Attr
}

func (scribble) Enabled(context.Context, slog.Level) bool { return true }

func (s scribble) Handle(ctx context.Context, r slog.Record) error {
	*s.got = append(*s.got, fmt.Sprintf("%v %s %v", ctx.Value(ctxKey{}), r.Message, s.attrs))
	return nil
}

func (s scribble) WithAttrs(attrs []slog.Attr) slog.Handler {
	kept := append(slices.Clip(s.attrs), attrs...)
	attrs[0] = slog.String("a", "scribbled")
	return scribble{got: s.got, attrs: kept}
}

func (s scribble) WithGroup(string) slog.Handler { return s }

// TestHeldLog_ReplayKeepsContextAndOwnAttrs: each record is replayed with the
// context it was logged with, and a destination that writes over the attrs
// of one record's scope leaves the next record's alone.
func TestHeldLog_ReplayKeepsContextAndOwnAttrs(t *testing.T) {
	held := &heldLog{}
	l := slog.New(&heldHandler{log: held}).With("a", 1)
	l.InfoContext(context.WithValue(t.Context(), ctxKey{}, "first-ctx"), "first")
	l.InfoContext(context.WithValue(t.Context(), ctxKey{}, "second-ctx"), "second")
	var got []string
	held.replay(slog.New(scribble{got: &got}))
	want := []string{"first-ctx first [a=1]", "second-ctx second [a=1]"}
	if !slices.Equal(got, want) {
		t.Errorf("replayed = %q, want %q", got, want)
	}
}
