// Package heldlog delivers log lines only from a goroutine that holds none of
// the locks they were logged under: an app's log handler may call back into
// the code that logged, and a handler called under that code's lock would
// wait on it forever.
package heldlog

import (
	"context"
	"log/slog"
	"slices"
	"sync"
)

// Gate stands between a logger and its destination. A record is queued while
// a holder of a lock the gate serves is between Hold and Release, or while
// another goroutine delivers, so a caller may return before its lines are
// delivered; otherwise its goroutine delivers the queue, oldest first. A
// handler that logs again, or calls code that does, finds those records
// queued behind the one it handles.
type Gate struct {
	to       *slog.Logger
	queue    []record
	mu       sync.Mutex
	holds    int
	draining bool
}

type record struct {
	ctx   context.Context
	to    slog.Handler
	scope []scope
	rec   slog.Record
}

// scope is one WithGroup step (group set) or WithAttrs step.
type scope struct {
	group string
	attrs []slog.Attr
}

// New returns a logger that logs to to through a new gate, and the gate. With a
// nil to it logs to slog.Default as that is when a line is logged, since an app
// may set its logger after it built what logs here.
func New(to *slog.Logger) (*slog.Logger, *Gate) {
	g := &Gate{to: to}
	return slog.New(&handler{gate: g}), g
}

// Hold queues every record from now on until the matching Release. The
// holder of a lock the gate serves calls it right after taking the lock.
func (g *Gate) Hold() {
	g.mu.Lock()
	g.holds++
	g.mu.Unlock()
}

// Release ends one Hold. The holder calls it right after freeing its lock;
// once no hold is left, it delivers what was queued.
func (g *Gate) Release() {
	g.mu.Lock()
	g.holds--
	g.drain()
}

// drain delivers the queue, oldest first, until it is empty or a hold is on,
// unless another goroutine delivers. It is entered with mu held and releases
// it. A record a destination panics on is dropped, and the rest stay queued
// for the next Handle or Release.
func (g *Gate) drain() {
	if g.draining {
		g.mu.Unlock()
		return
	}
	g.draining = true
	done := false
	defer func() {
		// A destination that panicked must not leave every later record queued.
		if !done {
			g.mu.Lock()
			g.draining = false
			g.mu.Unlock()
		}
	}()
	for g.holds == 0 && len(g.queue) > 0 {
		r := g.queue[0]
		g.queue = g.queue[1:]
		g.mu.Unlock()
		g.deliver(&r)
		g.mu.Lock()
	}
	g.draining, done = false, true
	g.mu.Unlock()
}

// deliver hands r to the destination with its logger's scope. The destination
// judges its level now, and each WithAttrs gets its own copy of the attrs: a
// destination may keep and change the slice it is handed.
func (g *Gate) deliver(r *record) {
	h := r.to
	for _, s := range r.scope {
		if s.group != "" {
			h = h.WithGroup(s.group)
		} else {
			h = h.WithAttrs(slices.Clone(s.attrs))
		}
	}
	if h.Enabled(r.ctx, r.rec.Level) {
		_ = h.Handle(r.ctx, r.rec)
	}
}

// handler is the gate's slog.Handler. It takes every level: the destination
// judges each record, with its scope, when it is delivered.
type handler struct {
	gate  *Gate
	scope []scope
}

func (*handler) Enabled(context.Context, slog.Level) bool { return true }

func (h *handler) Handle(ctx context.Context, r slog.Record) error { //nolint:gocritic // hugeParam: slog.Handler's own signature
	g := h.gate
	to := g.to
	if to == nil {
		to = slog.Default()
	}
	g.mu.Lock()
	g.queue = append(g.queue, record{ctx: ctx, to: to.Handler(), scope: h.scope, rec: r.Clone()})
	g.drain()
	return nil
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	return &handler{gate: h.gate, scope: append(slices.Clip(h.scope), scope{attrs: slices.Clone(attrs)})}
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &handler{gate: h.gate, scope: append(slices.Clip(h.scope), scope{group: name})}
}
