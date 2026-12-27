package heldlog

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"
)

// text is a destination that writes each line without its time.
func text(out *bytes.Buffer, level slog.Leveler) *slog.Logger {
	return slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
}

// TestGate_QueuesUntilTheLastHoldEnds: records logged while any hold is on
// reach the destination only once the last Release, in the order they were
// logged, with the attrs and groups their logger added; with no hold, a
// record goes straight through.
func TestGate_QueuesUntilTheLastHoldEnds(t *testing.T) {
	var out bytes.Buffer
	l, g := New(text(&out, slog.LevelInfo))
	g.Hold()
	l.With("a", 1).WithGroup("g").Info("first", "b", 2)
	g.Hold()
	l.Debug("below the level")
	g.Release()
	l.WithGroup("").Warn("second")
	if out.Len() != 0 {
		t.Fatalf("a held gate handed on %q", out.String())
	}
	g.Release()
	if want := "level=INFO msg=first a=1 g.b=2\nlevel=WARN msg=second\n"; out.String() != want {
		t.Fatalf("lines once released = %q, want %q", out.String(), want)
	}
	l.Info("after")
	if want := "level=INFO msg=first a=1 g.b=2\nlevel=WARN msg=second\nlevel=INFO msg=after\n"; out.String() != want {
		t.Errorf("lines with no hold = %q, want %q", out.String(), want)
	}
}

// levelByGroup is a destination that takes Debug only under the group
// "verbose", as a handler whose level depends on its scope may.
type levelByGroup struct {
	got     *[]string
	verbose bool
}

func (h levelByGroup) Enabled(_ context.Context, level slog.Level) bool {
	return h.verbose || level >= slog.LevelInfo
}

func (h levelByGroup) Handle(_ context.Context, r slog.Record) error {
	*h.got = append(*h.got, r.Message)
	return nil
}

func (h levelByGroup) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h levelByGroup) WithGroup(name string) slog.Handler {
	return levelByGroup{got: h.got, verbose: h.verbose || name == "verbose"}
}

// TestGate_DestinationJudgesAtDelivery: the destination's level, with the
// record's scope, decides when the record is delivered: a level raised while
// a record waited lets it through, and a scoped destination takes a level
// its base handler drops.
func TestGate_DestinationJudgesAtDelivery(t *testing.T) {
	var out bytes.Buffer
	var level slog.LevelVar
	level.Set(slog.LevelWarn)
	l, g := New(text(&out, &level))
	g.Hold()
	l.Info("kept")
	level.Set(slog.LevelInfo)
	g.Release()
	if want := "level=INFO msg=kept\n"; out.String() != want {
		t.Errorf("delivered = %q, want %q", out.String(), want)
	}
	var got []string
	scoped, _ := New(slog.New(levelByGroup{got: &got}))
	scoped.WithGroup("verbose").Debug("scoped debug")
	scoped.Debug("base debug")
	if want := []string{"scoped debug"}; !slices.Equal(got, want) {
		t.Errorf("delivered = %q, want %q", got, want)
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

// TestGate_DeliveryKeepsContextAndOwnAttrs: each record is delivered with the
// context it was logged with, and a destination that writes over the attrs
// of one record's scope leaves the next record's alone.
func TestGate_DeliveryKeepsContextAndOwnAttrs(t *testing.T) {
	var got []string
	l, g := New(slog.New(scribble{got: &got}))
	l = l.With("a", 1)
	g.Hold()
	l.InfoContext(context.WithValue(t.Context(), ctxKey{}, "first-ctx"), "first")
	l.InfoContext(context.WithValue(t.Context(), ctxKey{}, "second-ctx"), "second")
	g.Release()
	l.InfoContext(context.WithValue(t.Context(), ctxKey{}, "third-ctx"), "third")
	want := []string{"first-ctx first [a=1]", "second-ctx second [a=1]", "third-ctx third [a=1]"}
	if !slices.Equal(got, want) {
		t.Errorf("delivered = %q, want %q", got, want)
	}
}

// serial is a destination that holds its own mutex while it handles a
// record, as slog's handlers do, and calls onFirst on the first record.
type serial struct {
	mu      *sync.Mutex
	got     *[]string
	onFirst func()
}

func (serial) Enabled(context.Context, slog.Level) bool { return true }

func (s serial) Handle(_ context.Context, r slog.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	first := len(*s.got) == 0
	*s.got = append(*s.got, r.Message)
	if first {
		s.onFirst()
	}
	return nil
}

func (s serial) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s serial) WithGroup(string) slog.Handler      { return s }

// TestGate_AHandlerMayRunCodeThatLogs: a destination that holds its own lock
// while it calls code that takes the gate's lock and logs, on its own
// goroutine or another, gets that code's records after the one it handles,
// instead of waiting on itself.
func TestGate_AHandlerMayRunCodeThatLogs(t *testing.T) {
	for name, nested := range map[string]func(run func()){
		"same goroutine":    func(run func()) { run() },
		"another goroutine": func(run func()) { done := make(chan struct{}); go func() { defer close(done); run() }(); <-done },
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			var l *slog.Logger
			var g *Gate
			dest := serial{mu: &sync.Mutex{}, got: &got}
			dest.onFirst = func() {
				nested(func() {
					g.Hold()
					l.Info("nested")
					g.Release()
				})
			}
			l, g = New(slog.New(dest))
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				g.Hold()
				l.Info("outer")
				g.Release()
			}()
			select {
			case <-finished:
			case <-time.After(10 * time.Second):
				t.Fatal("the nested release still waited on the destination after 10s")
			}
			if want := []string{"outer", "nested"}; !slices.Equal(got, want) {
				t.Errorf("delivered = %q, want %q", got, want)
			}
		})
	}
}

// panicky panics on the record "boom" and records the others.
type panicky struct{ got *[]string }

func (panicky) Enabled(context.Context, slog.Level) bool { return true }

func (p panicky) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "boom" {
		panic("boom")
	}
	*p.got = append(*p.got, r.Message)
	return nil
}

func (p panicky) WithAttrs([]slog.Attr) slog.Handler { return p }
func (p panicky) WithGroup(string) slog.Handler      { return p }

// TestGate_APanickingDestinationLeavesTheGateWorking: when a destination
// panics on a record and the caller recovers, that record is dropped, the
// one queued behind it stays, and both it and the next record are delivered.
func TestGate_APanickingDestinationLeavesTheGateWorking(t *testing.T) {
	var got []string
	l, g := New(slog.New(panicky{got: &got}))
	g.Hold()
	l.Info("boom")
	l.Info("kept")
	func() {
		defer func() { _ = recover() }()
		g.Release()
	}()
	l.Info("after")
	if want := []string{"kept", "after"}; !slices.Equal(got, want) {
		t.Errorf("delivered = %q, want %q", got, want)
	}
}

// TestGate_AHoldStartedDuringDeliveryStopsIt: a hold that starts while a
// record is being delivered keeps the records behind it queued until that
// hold's Release.
func TestGate_AHoldStartedDuringDeliveryStopsIt(t *testing.T) {
	var got []string
	var g *Gate
	dest := serial{mu: &sync.Mutex{}, got: &got}
	dest.onFirst = func() { g.Hold() }
	l, g := New(slog.New(dest))
	g.Hold()
	l.Info("first")
	l.Info("second")
	g.Release()
	if want := []string{"first"}; !slices.Equal(got, want) {
		t.Fatalf("delivered under the new hold = %q, want %q", got, want)
	}
	g.Release()
	if want := []string{"first", "second"}; !slices.Equal(got, want) {
		t.Errorf("delivered once it ended = %q, want %q", got, want)
	}
}
