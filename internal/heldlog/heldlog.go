// Package heldlog keeps log lines back while their writer holds a lock: an
// app's log handler may call back into the code that logged, and a handler
// called under that code's lock would wait on it forever.
package heldlog

import (
	"context"
	"log/slog"
	"slices"
	"sync"
)

// Gate stands between a logger and its destination. Held, it keeps every
// record logged through it; released, it hands each record on as it comes.
type Gate struct {
	to      *slog.Logger
	records []record
	mu      sync.Mutex
	held    bool
}

type record struct {
	ctx   context.Context
	scope []scope
	rec   slog.Record
}

// scope is one WithGroup step (group set) or WithAttrs step.
type scope struct {
	group string
	attrs []slog.Attr
}

// New returns a logger that logs to to through a new released gate, and the
// gate.
func New(to *slog.Logger) (*slog.Logger, *Gate) {
	g := &Gate{to: to}
	return slog.New(&handler{gate: g}), g
}

// Hold keeps every record logged from now on. The holder of the lock the gate
// serves calls it right after taking the lock.
func (g *Gate) Hold() {
	g.mu.Lock()
	g.held = true
	g.mu.Unlock()
}

// Release lets records through again and returns the delivery of the ones it
// kept, in the order they were logged, which the caller runs once its lock is
// free.
func (g *Gate) Release() (deliver func()) {
	g.mu.Lock()
	records := g.records
	g.records, g.held = nil, false
	g.mu.Unlock()
	return func() {
		for i := range records {
			_ = g.deliver(&records[i])
		}
	}
}

// deliver hands r to the destination with its logger's scope. The destination
// judges its level now, and each WithAttrs gets its own copy of the attrs: a
// destination may keep and change the slice it is handed.
func (g *Gate) deliver(r *record) error {
	h := g.to.Handler()
	for _, s := range r.scope {
		if s.group != "" {
			h = h.WithGroup(s.group)
		} else {
			h = h.WithAttrs(slices.Clone(s.attrs))
		}
	}
	if !h.Enabled(r.ctx, r.rec.Level) {
		return nil
	}
	return h.Handle(r.ctx, r.rec)
}

// handler is the gate's slog.Handler.
type handler struct {
	gate  *Gate
	scope []scope
}

// Enabled takes every level while the gate is held, since the destination
// judges a kept record when it is delivered.
func (h *handler) Enabled(ctx context.Context, level slog.Level) bool {
	g := h.gate
	g.mu.Lock()
	held := g.held
	g.mu.Unlock()
	return held || g.to.Handler().Enabled(ctx, level)
}

func (h *handler) Handle(ctx context.Context, r slog.Record) error { //nolint:gocritic // hugeParam: slog.Handler's own signature
	g := h.gate
	g.mu.Lock()
	if g.held {
		g.records = append(g.records, record{ctx: ctx, scope: h.scope, rec: r.Clone()})
		g.mu.Unlock()
		return nil
	}
	g.mu.Unlock()
	return g.deliver(&record{ctx: ctx, scope: h.scope, rec: r})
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
