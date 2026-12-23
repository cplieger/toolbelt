package heldlog

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"testing"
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

// TestGate_KeepsRecordsUntilDelivered: a held gate hands nothing on, Release
// lets the next records through at once, and its delivery hands the kept ones
// on in the order they were logged, with the attrs and groups their logger
// added.
func TestGate_KeepsRecordsUntilDelivered(t *testing.T) {
	var out bytes.Buffer
	l, g := New(text(&out, slog.LevelInfo))
	g.Hold()
	l.With("a", 1).WithGroup("g").Info("first", "b", 2)
	l.Debug("below the level")
	l.WithGroup("").Warn("second")
	if out.Len() != 0 {
		t.Fatalf("a held gate handed on %q", out.String())
	}
	deliver := g.Release()
	l.Info("after")
	if want := "level=INFO msg=after\n"; out.String() != want {
		t.Fatalf("lines once released = %q, want %q", out.String(), want)
	}
	deliver()
	if want := "level=INFO msg=after\nlevel=INFO msg=first a=1 g.b=2\nlevel=WARN msg=second\n"; out.String() != want {
		t.Errorf("lines once delivered = %q, want %q", out.String(), want)
	}
	out.Reset()
	g.Release()()
	if out.Len() != 0 {
		t.Errorf("a second delivery handed on %q, want nothing", out.String())
	}
}

// TestGate_DestinationJudgesAtDelivery: a record kept below the destination's
// level when it was logged is handed on when the level allows it at delivery,
// and a released gate asks the destination's level before a record is built.
func TestGate_DestinationJudgesAtDelivery(t *testing.T) {
	var out bytes.Buffer
	var level slog.LevelVar
	level.Set(slog.LevelWarn)
	l, g := New(text(&out, &level))
	g.Hold()
	l.Info("kept")
	level.Set(slog.LevelInfo)
	g.Release()()
	if want := "level=INFO msg=kept\n"; out.String() != want {
		t.Errorf("delivered = %q, want %q", out.String(), want)
	}
	if l.Enabled(t.Context(), slog.LevelDebug) {
		t.Error("a released gate enables a level its destination drops")
	}
	g.Hold()
	if !l.Enabled(t.Context(), slog.LevelDebug) {
		t.Error("a held gate does not keep a level its destination may take at delivery")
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

func (s scribble) Handle(ctx context.Context, r slog.Record) error { //nolint:gocritic // hugeParam: slog.Handler's own signature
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
// of one record's scope leaves the next record's alone, held or not.
func TestGate_DeliveryKeepsContextAndOwnAttrs(t *testing.T) {
	var got []string
	l, g := New(slog.New(scribble{got: &got}))
	l = l.With("a", 1)
	g.Hold()
	l.InfoContext(context.WithValue(t.Context(), ctxKey{}, "first-ctx"), "first")
	l.InfoContext(context.WithValue(t.Context(), ctxKey{}, "second-ctx"), "second")
	g.Release()()
	l.InfoContext(context.WithValue(t.Context(), ctxKey{}, "third-ctx"), "third")
	want := []string{"first-ctx first [a=1]", "second-ctx second [a=1]", "third-ctx third [a=1]"}
	if !slices.Equal(got, want) {
		t.Errorf("delivered = %q, want %q", got, want)
	}
}
